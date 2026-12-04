package main

// Drill lifecycle: planning, approval, re-validation and the user actions.
// The phase runner (create, wait, review, cleanup) is in drill_run.go.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

type Engine struct {
	store    *DrillStore
	client   func() (*Client, error)
	teamList func() []string // the configured team IDs a drill may use
	actor    string          // who is operating the app, for the audit log
	// thresholds returns the red and amber limits used to colour reports
	thresholds func() (float64, float64)
	// timeZone is the zone that schedule dates and times are entered in
	timeZone func() string

	now   func() time.Time
	wait  time.Duration // from the last incident to the review
	poll  time.Duration // incident status refresh while waiting
	retry time.Duration // pause after a runner error
	size  int           // EPs per phase

	op sync.Mutex // one user action at a time

	mu      sync.Mutex // everything below, and every Drill
	drills  []*Drill
	dryRun  *Drill
	running chan struct{} // closed when the runner exits; nil when idle
	resumed bool          // the runner continues work from before a restart
	wake    chan struct{}
	stop    chan struct{}
	stopped bool
}

const (
	actorApp    = "app"
	drillWait   = 90 * time.Minute
	statusPoll  = 30 * time.Second
	titlePrefix = "[DRILL - NO ACTION ON PRODUCTION]"
)

var errBusy = errors.New("another drill action is still in progress")

func NewEngine(store *DrillStore, client func() (*Client, error), teamList func() []string, actor string) (*Engine, error) {
	drills, err := store.LoadAll()
	if err != nil {
		return nil, fmt.Errorf("load drills: %w", err)
	}
	return &Engine{
		store: store, client: client, teamList: teamList, actor: actor,
		now: time.Now, wait: drillWait, poll: statusPoll, retry: 30 * time.Second, size: phaseSize,
		drills: drills, wake: make(chan struct{}, 1), stop: make(chan struct{}),
	}, nil
}

// Resume continues whatever was in progress when the app last stopped.
func (e *Engine) Resume() {
	e.mu.Lock()
	d := e.activeLocked()
	var interrupted, run bool
	if d != nil {
		interrupted = d.Status == StatusPlanning
		run = d.runningPhase() != nil || d.Ending != ""
		e.resumed = run
	}
	e.mu.Unlock()
	if interrupted {
		_ = e.update(d, func() { e.markEnded(d, "plan generation was interrupted") })
	}
	if run {
		e.audit(d, 0, actorApp, "resume", "", nil, "continuing after restart")
		e.startRunner(d)
	}
}

// Stop asks the runner to stop between steps and waits up to the timeout.
func (e *Engine) Stop(timeout time.Duration) {
	e.mu.Lock()
	if !e.stopped {
		e.stopped = true
		close(e.stop)
	}
	done := e.running
	e.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
}

func (e *Engine) activeLocked() *Drill {
	for i := len(e.drills) - 1; i >= 0; i-- {
		if e.drills[i].Status != StatusEnded {
			return e.drills[i]
		}
	}
	return nil
}

func (e *Engine) active() *Drill {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeLocked()
}

// update applies a change to a drill and saves it. All writes go through here.
func (e *Engine) update(d *Drill, change func()) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
	if err := e.store.Save(d); err != nil {
		d.Error = "cannot save drill state: " + err.Error()
		return errors.New(d.Error)
	}
	return nil
}

func (e *Engine) audit(d *Drill, phase int, actor, action, target string, err error, detail string) {
	a := AuditEntry{Time: e.now(), Actor: actor, Action: action, Phase: phase, Target: target, Result: "ok", Detail: detail}
	if d != nil {
		a.Drill = d.ID
	}
	if err != nil {
		a.Result = "failed"
		a.Detail = strings.TrimPrefix(detail+": "+err.Error(), ": ")
	}
	e.store.Audit(a)
}

func (e *Engine) markEnded(d *Drill, note string) {
	t := e.now()
	d.Status, d.EndedAt, d.EndNote = StatusEnded, &t, note
	d.Ending = ""
}

// ---- reading PagerDuty ----

// Teams lists the teams a drill may target: those configured in Settings.
func (e *Engine) Teams(ctx context.Context) ([]Team, error) {
	allowed := toSet(e.teamList())
	if len(allowed) == 0 {
		return nil, errors.New("no team IDs are configured: list them under 'Only include these teams' on the Settings tab")
	}
	c, err := e.client()
	if err != nil {
		return nil, err
	}
	all, err := fetchAll[Team](ctx, c, "/teams", nil, "teams")
	if err != nil {
		return nil, err
	}
	out := []Team{}
	for _, t := range all {
		if allowed[t.ID] {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// onCallSpans returns, per escalation policy, who could be paged and when
// between since and until.
func (e *Engine) onCallSpans(ctx context.Context, c *Client, eps []EscalationPolicy, since, until time.Time) (map[string][]onCallSpan, error) {
	out := map[string][]onCallSpan{}
	// query in pieces: PagerDuty limits both the range and the result count. The
	// pieces run together, held back by the shared rate limiter.
	const piece = 14 * 24 * time.Hour
	var queries []url.Values
	for from := since.UTC(); from.Before(until); from = from.Add(piece) {
		to := from.Add(piece)
		if to.After(until) {
			to = until.UTC()
		}
		for i := 0; i < len(eps); i += 25 {
			q := url.Values{"since": {from.Format(time.RFC3339)}, "until": {to.Format(time.RFC3339)}}
			for _, ep := range eps[i:min(i+25, len(eps))] {
				q.Add("escalation_policy_ids[]", ep.ID)
			}
			queries = append(queries, q)
		}
	}
	results := make([][]Oncall, len(queries))
	errs := make([]error, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Add(1)
		go func(i int, q url.Values) {
			defer wg.Done()
			results[i], errs[i] = fetchAll[Oncall](ctx, c, "/oncalls", q, "oncalls")
		}(i, q)
	}
	wg.Wait()
	for i, ocs := range results {
		if errs[i] != nil {
			return nil, errs[i]
		}
		for _, o := range ocs {
			if o.User.ID == "" {
				continue
			}
			sp := onCallSpan{user: UserRef{o.User.ID, o.User.Summary}, level: o.Level}
			if o.Start != nil {
				sp.start = *o.Start
			}
			if o.End != nil {
				sp.end = *o.End
			}
			out[o.EscalationPolicy.ID] = append(out[o.EscalationPolicy.ID], sp)
		}
	}
	members := map[string][]Member{}
	for _, ep := range eps {
		for level, r := range ep.Rules {
			for _, t := range r.Targets {
				if !strings.HasPrefix(t.Type, "team") {
					continue
				}
				if members[t.ID] == nil {
					m, err := fetchAll[Member](ctx, c, "/teams/"+url.PathEscape(t.ID)+"/members", nil, "members")
					if err != nil {
						return nil, err
					}
					members[t.ID] = m
				}
				for _, m := range members[t.ID] {
					out[ep.ID] = append(out[ep.ID], onCallSpan{user: UserRef{m.User.ID, m.User.Summary}, level: level + 1})
				}
			}
		}
	}
	return out, nil
}

// onCalls returns, per escalation policy, everyone who could be paged between
// now and the end of a phase.
func (e *Engine) onCalls(ctx context.Context, c *Client, eps []EscalationPolicy) (map[string][]UserRef, error) {
	since := e.now().UTC()
	until := since.Add(e.wait)
	spans, err := e.onCallSpans(ctx, c, eps, since, until)
	if err != nil {
		return nil, err
	}
	out := map[string][]UserRef{}
	for ep, sp := range spans {
		// PagerDuty already limited the entries to the requested period
		all := map[string]UserRef{}
		for _, o := range sp {
			if all[o.user.ID].Name == "" {
				all[o.user.ID] = o.user
			}
		}
		out[ep] = sortUsers(all)
	}
	return out, nil
}

// policies returns the escalation policies belonging to the given teams.
func policies(ctx context.Context, c *Client, teamIDs []string) ([]EscalationPolicy, error) {
	// list everything and filter here: a team_ids[] query over many teams
	// exceeds PagerDuty's 4096 character URL limit (HTTP 414)
	all, err := fetchAll[EscalationPolicy](ctx, c, "/escalation_policies", nil, "escalation_policies")
	if err != nil {
		return nil, err
	}
	in := toSet(teamIDs)
	var out []EscalationPolicy
	for _, ep := range all {
		if len(ep.Teams) > 0 && in[ep.Teams[0].ID] {
			out = append(out, ep)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+out[i].ID < out[j].Name+out[j].ID })
	return out, nil
}

// serviceName renders the run's naming convention for one escalation policy.
func serviceName(template, runLabel, epName, teamName string) string {
	s := strings.NewReplacer("<RunLabel>", runLabel, "<EPName>", epName, "<TeamName>", teamName).Replace(template)
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\<>&`, r) {
			return '-'
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func checkTemplate(template, runLabel string) error {
	if strings.TrimSpace(template) == "" {
		return errors.New("the service name convention is empty")
	}
	rest := strings.NewReplacer("<RunLabel>", "", "<EPName>", "", "<TeamName>", "").Replace(template)
	if strings.ContainsAny(rest, "<>") {
		return errors.New("the service name convention may only use the placeholders <RunLabel>, <EPName> and <TeamName>")
	}
	if strings.Contains(template, "<RunLabel>") && strings.TrimSpace(runLabel) == "" {
		return errors.New("enter a run label (the convention uses <RunLabel>)")
	}
	return nil
}

// checkNames requires non-empty names, unique among the drill's EPs and not
// used by any existing service.
func checkNames(ctx context.Context, c *Client, eps []*PlanEP) error {
	existing, err := fetchAll[Service](ctx, c, "/services", nil, "services")
	if err != nil {
		return err
	}
	taken := map[string]string{}
	for _, s := range existing {
		taken[strings.ToLower(s.Name)] = "an existing service"
	}
	for _, ep := range eps {
		if ep.FailReason != "" {
			continue
		}
		if ep.ServiceName == "" {
			return fmt.Errorf("the service name for %q is empty", ep.Name)
		}
		k := strings.ToLower(ep.ServiceName)
		if other := taken[k]; other != "" {
			return fmt.Errorf("service name %q (for %q) is already used by %s: change the convention or run label", ep.ServiceName, ep.Name, other)
		}
		taken[k] = fmt.Sprintf("escalation policy %q", ep.Name)
	}
	return nil
}

// planEPs reads the eligible escalation policies of the selected teams.
func (e *Engine) planEPs(ctx context.Context, c *Client, cfg *DrillConfig) ([]*PlanEP, []EscalationPolicy, error) {
	teams, err := e.Teams(ctx)
	if err != nil {
		return nil, nil, err
	}
	names := map[string]string{}
	for _, t := range teams {
		names[t.ID] = t.Name
	}
	cfg.TeamNames = nil
	for _, id := range cfg.TeamIDs {
		if names[id] == "" {
			return nil, nil, fmt.Errorf("team %s is not in the configured team list or does not exist", id)
		}
		cfg.TeamNames = append(cfg.TeamNames, names[id])
	}
	eps, err := policies(ctx, c, cfg.TeamIDs)
	if err != nil {
		return nil, nil, err
	}
	if len(eps) == 0 {
		return nil, nil, errors.New("the selected teams have no escalation policies")
	}
	var out []*PlanEP
	for _, ep := range eps {
		team := ep.Teams[0].ID
		out = append(out, &PlanEP{EPID: ep.ID, Name: ep.Name, URL: ep.HTMLURL, TeamID: team, TeamName: names[team],
			ServiceName: serviceName(cfg.NameTemplate, cfg.RunLabel, ep.Name, names[team])})
	}
	return out, eps, nil
}

// assign reads the on-calls of todo and puts them into phases numbered from
// first. ran and done are the phases and EPs that have already run.
func (e *Engine) assign(ctx context.Context, c *Client, cfg *DrillConfig, plan *Plan, todo, done []*PlanEP, all []EscalationPolicy, ran []*Phase, first int) ([]*Phase, error) {
	want := map[string]bool{}
	for _, ep := range todo {
		want[ep.EPID] = true
	}
	var eps []EscalationPolicy
	for _, ep := range all {
		if want[ep.ID] {
			eps = append(eps, ep)
		}
	}
	if cfg.Schedule == nil {
		users, err := e.onCalls(ctx, c, eps)
		if err != nil {
			return nil, err
		}
		for _, ep := range todo {
			ep.Users, ep.Primary = users[ep.EPID], nil
		}
		return pendingPhases(assignPhases(plan, todo, first, e.size), first), nil
	}
	slots, err := cfg.Schedule.slots(e.now())
	if err != nil {
		return nil, err
	}
	// a slot that already ran a phase is not offered again
	used := map[int64]bool{}
	for _, p := range ran {
		if p.PlannedStart != nil {
			used[p.PlannedStart.Unix()] = true
		}
	}
	free := slots[:0]
	for _, s := range slots {
		if !used[s.start.Unix()] {
			free = append(free, s)
		}
	}
	if len(todo) == 0 {
		return nil, nil
	}
	if len(free) == 0 {
		return nil, errors.New("no unused time slot remains: extend the end date or add time windows")
	}
	spans, err := e.onCallSpans(ctx, c, eps, free[0].start, free[len(free)-1].end())
	if err != nil {
		return nil, err
	}
	return schedulePhases(plan, todo, done, free, spans, first, e.size)
}

func pendingPhases(ids [][]string, first int) []*Phase {
	var out []*Phase
	for i, p := range ids {
		out = append(out, &Phase{Number: first + i, Status: PhasePending, EPIDs: p, Items: []*Item{}})
	}
	return out
}

// withSchedule normalises a requested schedule; none means unscheduled.
func (e *Engine) withSchedule(sc *Schedule) (*Schedule, error) {
	if sc == nil || sc.Mode == "" {
		return nil, nil
	}
	cp := *sc
	cp.TimeZone = "UTC"
	if e.timeZone != nil {
		cp.TimeZone = e.timeZone()
	}
	if _, err := cp.slots(e.now()); err != nil {
		return nil, err
	}
	return &cp, nil
}

// ---- user actions ----

type PlanRequest struct {
	DrillConfig
	DryRun bool `json:"dry_run"`
}

// CreatePlan generates a drill plan. It only reads from PagerDuty. A dry run is
// kept in memory; a real drill is saved awaiting approval.
func (e *Engine) CreatePlan(ctx context.Context, req PlanRequest) (err error) {
	if !e.op.TryLock() {
		return errBusy
	}
	defer e.op.Unlock()
	cfg := req.DrillConfig
	if e.thresholds != nil {
		cfg.RedBelow, cfg.AmberBelow = e.thresholds()
	}
	cfg.TeamIDs = cleanList(cfg.TeamIDs)
	cfg.RunLabel, cfg.FromEmail = strings.TrimSpace(cfg.RunLabel), strings.TrimSpace(cfg.FromEmail)
	action := "drill start"
	if req.DryRun {
		action = "dry run"
	}
	var d *Drill
	defer func() {
		if err != nil {
			e.audit(d, 0, e.actor, action, "", err, "")
		}
	}()
	if !req.DryRun && e.active() != nil {
		return errors.New("a drill is already active: end or discard it first")
	}
	if len(cfg.TeamIDs) == 0 {
		return errors.New("select at least one team")
	}
	if err := checkTemplate(cfg.NameTemplate, cfg.RunLabel); err != nil {
		return err
	}
	if !req.DryRun && cfg.FromEmail == "" {
		return errors.New("enter the PagerDuty user email to create and resolve incidents as")
	}
	if cfg.Schedule, err = e.withSchedule(cfg.Schedule); err != nil {
		return err
	}
	c, err := e.client()
	if err != nil {
		return err
	}
	if cfg.FromEmail != "" {
		if err := checkUser(ctx, c, cfg.FromEmail); err != nil {
			return err
		}
	}
	now := e.now()
	d = &Drill{ID: "D" + now.Format("20060102-150405") + fmt.Sprintf("-%04x", newSeed()&0xffff), CreatedAt: now, Status: StatusPlanning, Config: cfg, Phases: []*Phase{}}
	if !req.DryRun {
		if err := e.update(d, func() { e.drills = append(e.drills, d) }); err != nil {
			return err
		}
	}
	err = func() error {
		eps, all, err := e.planEPs(ctx, c, &d.Config)
		if err != nil {
			return err
		}
		plan := Plan{Seed: newSeed(), CreatedAt: e.now(), EPs: eps}
		phases, err := e.assign(ctx, c, &d.Config, &plan, eps, nil, all, nil, 1)
		if err != nil {
			return err
		}
		if err := checkNames(ctx, c, eps); err != nil {
			return err
		}
		apply := func() {
			d.Plan, d.Phases, d.Status = plan, phases, StatusAwaiting
			d.Report = buildReport(d, e.now())
		}
		if req.DryRun {
			e.mu.Lock()
			defer e.mu.Unlock()
			apply()
			e.dryRun = d
			return nil
		}
		return e.update(d, apply)
	}()
	if err != nil {
		if !req.DryRun {
			_ = e.update(d, func() { e.markEnded(d, "plan generation failed: "+err.Error()) })
		}
		return err
	}
	e.audit(d, 0, e.actor, action, strings.Join(d.Config.TeamNames, ", "), nil,
		fmt.Sprintf("%d escalation policies, %d phases", len(d.Plan.EPs), len(d.Phases)))
	return nil
}

func checkUser(ctx context.Context, c *Client, email string) error {
	users, err := fetchAll[User](ctx, c, "/users", url.Values{"query": {email}}, "users")
	if err != nil {
		return err
	}
	for _, u := range users {
		if strings.EqualFold(u.Email, email) {
			return nil
		}
	}
	return fmt.Errorf("no PagerDuty user has the email %q", email)
}

// begin locks out other actions and returns the active drill.
func (e *Engine) begin() (*Drill, func(), error) {
	if !e.op.TryLock() {
		return nil, nil, errBusy
	}
	d := e.active()
	if d == nil {
		e.op.Unlock()
		return nil, nil, errors.New("there is no active drill")
	}
	return d, e.op.Unlock, nil
}

func (e *Engine) phaseRunning(d *Drill) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return d.runningPhase() != nil || d.Ending != ""
}

// Approve locks the reviewed plan. The seed identifies which plan was reviewed.
func (e *Engine) Approve(seed uint64, confirm bool) error {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	switch {
	case !confirm:
		return errors.New("approval needs explicit confirmation")
	case d.Status != StatusAwaiting:
		return fmt.Errorf("the plan cannot be approved while the drill is %s", d.Status)
	case d.Plan.Seed != seed:
		return errors.New("the plan changed since you reviewed it: reload and review it again")
	}
	t := e.now()
	err = e.update(d, func() { d.Status, d.Plan.ApprovedAt = StatusApproved, &t })
	e.audit(d, 0, e.actor, "plan approved", "", err, fmt.Sprintf("seed %d", seed))
	return err
}

// Discard ends a drill that has not run anything.
func (e *Engine) Discard() error {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	for _, p := range d.Phases {
		if p.Status != PhasePending {
			return errors.New("phases have already run: use End drill instead")
		}
	}
	err = e.update(d, func() { e.markEnded(d, "discarded without running"); d.Report = buildReport(d, e.now()) })
	e.audit(d, 0, e.actor, "drill end", "", err, "discarded")
	return err
}

// Regenerate makes a new random plan before approval.
func (e *Engine) Regenerate(ctx context.Context) error {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	if d.Status != StatusAwaiting {
		return errors.New("a plan can only be regenerated before it is approved")
	}
	return e.replan(ctx, d, "plan regenerated", nil)
}

// Replan regenerates all unrun phases; the result needs approval again. A
// schedule, when given, replaces the drill's (for example to extend it).
func (e *Engine) Replan(ctx context.Context, schedule ...*Schedule) error {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	if e.phaseRunning(d) {
		return errors.New("a phase is running")
	}
	if d.Status != StatusApproved && d.Status != StatusAwaiting {
		return fmt.Errorf("cannot re-plan while the drill is %s", d.Status)
	}
	var sc *Schedule
	if len(schedule) > 0 {
		sc = schedule[0]
	}
	return e.replan(ctx, d, "re-plan", sc)
}

func (e *Engine) replan(ctx context.Context, d *Drill, action string, schedule *Schedule) (err error) {
	defer func() { e.audit(d, 0, e.actor, action, "", err, "") }()
	c, err := e.client()
	if err != nil {
		return err
	}
	var ran []*Phase
	for _, p := range d.Phases {
		if p.Status != PhasePending {
			ran = append(ran, p)
		}
	}
	cfg := d.Config
	if schedule != nil && cfg.Schedule != nil {
		if cfg.Schedule, err = e.withSchedule(schedule); err != nil {
			return err
		}
		if cfg.Schedule == nil {
			return errors.New("a scheduled drill cannot become unscheduled")
		}
	}
	fresh, all, err := e.planEPs(ctx, c, &cfg)
	if err != nil {
		return err
	}
	var keep, todo []*PlanEP
	if len(ran) == 0 {
		todo = fresh
	} else {
		// EPs that ran or failed are consumed; the rest are planned again.
		unrun := map[string]bool{}
		for _, p := range d.Phases {
			if p.Status == PhasePending {
				for _, id := range p.EPIDs {
					unrun[id] = true
				}
			}
		}
		byID := map[string]*PlanEP{}
		for _, ep := range fresh {
			byID[ep.EPID] = ep
		}
		for _, old := range d.Plan.EPs {
			cp := *old
			switch {
			case !unrun[old.EPID]:
				keep = append(keep, &cp)
			case byID[old.EPID] == nil:
				cp.FailReason, cp.Phase = "escalation policy no longer exists for the selected teams", 0
				keep = append(keep, &cp)
			default:
				todo = append(todo, byID[old.EPID])
			}
		}
	}
	plan := Plan{Seed: newSeed(), CreatedAt: e.now()}
	first := len(ran) + 1
	var done []*PlanEP // EPs that were paged: their responders count as reached
	for _, p := range ran {
		for _, id := range p.EPIDs {
			if ep := d.planEP(id); ep != nil {
				done = append(done, ep)
			}
		}
	}
	phases, err := e.assign(ctx, c, &cfg, &plan, todo, done, all, ran, first)
	if err != nil {
		return err
	}
	if err := checkNames(ctx, c, todo); err != nil {
		return err
	}
	plan.EPs = append(keep, todo...)
	return e.update(d, func() {
		d.Plan, d.Status, d.Error = plan, StatusAwaiting, ""
		d.Config.Schedule = cfg.Schedule
		d.Phases = append(ran, phases...)
		d.Report = buildReport(d, e.now())
	})
}

type Problem struct {
	EPID   string `json:"ep_id"`
	EPName string `json:"ep_name"`
	Reason string `json:"reason"` // counted against the EP if it is removed
	Detail string `json:"detail"`
}

// revalidate checks that each EP still has on-calls and that no user is shared.
func revalidate(eps []*PlanEP, users map[string][]UserRef, exists map[string]bool) []Problem {
	var out []Problem
	owner := map[string][]*PlanEP{}
	for _, ep := range eps {
		switch {
		case !exists[ep.EPID]:
			out = append(out, Problem{ep.EPID, ep.Name, "escalation policy no longer exists", "not found among the selected teams' escalation policies"})
		case len(users[ep.EPID]) == 0:
			out = append(out, Problem{ep.EPID, ep.Name, reasonNoOncalls, "nobody is on call at any level"})
		}
		for _, u := range users[ep.EPID] {
			owner[u.ID] = append(owner[u.ID], ep)
		}
	}
	for _, ep := range eps {
		var parts []string
		for _, u := range users[ep.EPID] {
			var others []string
			for _, o := range owner[u.ID] {
				if o != ep {
					others = append(others, fmt.Sprintf("%q", o.Name))
				}
			}
			if len(others) > 0 {
				parts = append(parts, u.Name+" is also on "+strings.Join(others, ", "))
			}
		}
		if len(parts) > 0 {
			out = append(out, Problem{ep.EPID, ep.Name, reasonConflict, strings.Join(parts, "; ")})
		}
	}
	return out
}

// currentState re-reads the on-calls of the drill's escalation policies.
func (e *Engine) currentState(ctx context.Context, c *Client, d *Drill, epIDs []string) (map[string][]UserRef, map[string]bool, error) {
	all, err := policies(ctx, c, d.Config.TeamIDs)
	if err != nil {
		return nil, nil, err
	}
	want := toSet(epIDs)
	var eps []EscalationPolicy
	exists := map[string]bool{}
	for _, ep := range all {
		if want[ep.ID] {
			eps = append(eps, ep)
			exists[ep.ID] = true
		}
	}
	users, err := e.onCalls(ctx, c, eps)
	return users, exists, err
}

// StartPhase runs the next planned phase. remove lists EPs, reported by an
// earlier attempt, to drop as failed. Problems mean nothing was created.
func (e *Engine) StartPhase(ctx context.Context, remove []string) (problems []Problem, err error) {
	d, done, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer done()
	if d.Status != StatusApproved {
		return nil, fmt.Errorf("no phase can start until the plan is approved (the drill is %s)", d.Status)
	}
	if e.phaseRunning(d) {
		return nil, errors.New("a phase is already running")
	}
	p := d.nextPhase()
	if p == nil {
		return nil, errors.New("no unused escalation policies remain")
	}
	defer func() {
		if err != nil {
			e.audit(d, p.Number, e.actor, "phase start", "", err, "")
		}
	}()
	if err := inSlot(p, e.now()); err != nil {
		return nil, err
	}
	c, err := e.client()
	if err != nil {
		return nil, err
	}
	if err := checkUser(ctx, c, d.Config.FromEmail); err != nil {
		return nil, err
	}
	users, exists, err := e.currentState(ctx, c, d, p.EPIDs)
	if err != nil {
		return nil, fmt.Errorf("re-validation failed, nothing was created: %w", err)
	}
	var eps []*PlanEP
	for _, id := range p.EPIDs {
		eps = append(eps, d.planEP(id))
	}
	found := revalidate(eps, users, exists)
	drop := map[string]string{}
	requested := toSet(remove)
	for _, pr := range found {
		if requested[pr.EPID] && drop[pr.EPID] == "" {
			drop[pr.EPID] = pr.Reason
		}
	}
	var rest []*PlanEP
	for _, ep := range eps {
		if drop[ep.EPID] == "" {
			rest = append(rest, ep)
		}
	}
	if left := revalidate(rest, users, exists); len(left) > 0 {
		e.audit(d, p.Number, e.actor, "re-validation", "", errors.New("phase not started"), fmt.Sprintf("%d problems", len(left)))
		return found, nil
	}
	now := e.now()
	err = e.update(d, func() {
		for id, reason := range drop {
			ep := d.planEP(id)
			ep.FailReason, ep.Phase = reason, 0
		}
		p.EPIDs, p.Items = []string{}, []*Item{}
		for _, ep := range rest {
			ep.Users = users[ep.EPID]
			p.EPIDs = append(p.EPIDs, ep.EPID)
			p.Items = append(p.Items, &Item{EPID: ep.EPID, EPName: ep.Name, TeamID: ep.TeamID, TeamName: ep.TeamName, ServiceName: ep.ServiceName})
		}
		p.StartedAt, d.Error = &now, ""
		p.Status = PhaseCreating
		if len(rest) == 0 {
			p.Status, p.EndedAt = PhaseDone, &now
		}
		d.Report = buildReport(d, now)
	})
	if err != nil {
		return nil, err
	}
	for id, reason := range drop {
		e.audit(d, p.Number, e.actor, "EP removed", d.planEP(id).Name, errors.New(reason), "")
	}
	e.audit(d, p.Number, e.actor, "phase start", "", nil, fmt.Sprintf("%d escalation policies", len(rest)))
	if len(rest) > 0 {
		e.startRunner(d)
	}
	return nil, nil
}

// inSlot refuses to start a scheduled phase outside its planned time.
func inSlot(p *Phase, now time.Time) error {
	if p.PlannedStart == nil || p.StartBy == nil {
		return nil
	}
	if now.Before(*p.PlannedStart) {
		return fmt.Errorf("phase %d is planned for %s and cannot start before then", p.Number, stamp(p.PlannedStart))
	}
	if now.After(*p.StartBy) {
		return fmt.Errorf("phase %d had to start by %s: re-plan the remaining phases", p.Number, stamp(p.StartBy))
	}
	return nil
}

// End ends the active drill. With a phase in progress, mode chooses between
// reviewing it now and cancelling it.
func (e *Engine) End(mode string) error {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	e.mu.Lock()
	p := d.runningPhase()
	e.mu.Unlock()
	if p != nil {
		if mode != EndReview && mode != EndCancel {
			return errors.New("a phase is in progress: choose to review it now or cancel it")
		}
		if mode == EndCancel && p.Status == PhaseReviewing {
			mode = EndReview // the review is already resolving and cleaning up
		}
	} else {
		mode = EndReview
	}
	err = e.update(d, func() { d.Ending = mode })
	e.audit(d, 0, e.actor, "drill end requested", "", err, mode)
	if err != nil {
		return err
	}
	e.startRunner(d)
	return nil
}
