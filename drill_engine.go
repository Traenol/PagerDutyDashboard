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
	for _, d := range drills {
		if d.Report != nil { // recompute so that older drills show the current metrics
			d.Report = buildReport(d, d.Report.GeneratedAt)
		}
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
// now and the end of a phase, and who of them is at level 1.
func (e *Engine) onCalls(ctx context.Context, c *Client, eps []EscalationPolicy) (all, primary map[string][]UserRef, err error) {
	since := e.now().UTC()
	until := since.Add(e.wait)
	spans, err := e.onCallSpans(ctx, c, eps, since, until)
	if err != nil {
		return nil, nil, err
	}
	all, primary = map[string][]UserRef{}, map[string][]UserRef{}
	for ep, sp := range spans {
		// PagerDuty already limited the entries to the requested period
		all[ep], primary[ep] = usersBetween(sp, since, until)
	}
	return all, primary, nil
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
	members, err := epMembers(ctx, c, eps, e.now())
	if err != nil {
		return nil, nil, err
	}
	services, err := epServices(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	var out []*PlanEP
	for _, ep := range eps {
		team := ep.Teams[0].ID
		out = append(out, &PlanEP{EPID: ep.ID, Name: ep.Name, URL: ep.HTMLURL, TeamID: team, TeamName: names[team], Members: members[ep.ID], Services: serviceList(services, ep.ID), Path: pathOf(ep),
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
	size, count := cfg.size(e.size), cfg.PhaseCount
	if count > 0 {
		count -= len(ran) // a re-plan spreads what is left over the phases left
		if count < 1 {
			count = 1
		}
	}
	if cfg.Schedule == nil {
		if count == 0 {
			users, primary, err := e.onCalls(ctx, c, eps)
			if err != nil {
				return nil, err
			}
			for _, ep := range todo {
				ep.Users, ep.Primary = users[ep.EPID], primary[ep.EPID]
			}
			return pendingPhases(assignPhases(plan, todo, first, size), first), nil
		}
		// a set number of phases, any time: every phase sees the same on-calls
		now := e.now()
		spans, err := e.onCallSpans(ctx, c, eps, now, now.Add(e.wait))
		if err != nil {
			return nil, err
		}
		slots := make([]slot, count)
		for i := range slots {
			slots[i] = slot{now, now}
		}
		phases, err := schedulePhases(plan, todo, done, slots, spans, first, size, count)
		for _, p := range phases {
			p.PlannedStart, p.StartBy = nil, nil
		}
		return phases, err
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
	return schedulePhases(plan, todo, done, free, spans, first, size, count)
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
	// Simulate makes a mock drill: a dry run with invented responses and a full report.
	Simulate bool `json:"simulate"`
}

// CreatePlan generates a drill plan. It only reads from PagerDuty. A dry run is
// kept in memory; a real drill is saved awaiting approval.
func (e *Engine) CreatePlan(ctx context.Context, req PlanRequest) (err error) {
	if !e.op.TryLock() {
		return errBusy
	}
	defer e.op.Unlock()
	cfg := req.DrillConfig
	cfg.ImportedFrom = "" // only ImportPlan sets it
	if e.thresholds != nil {
		cfg.RedBelow, cfg.AmberBelow = e.thresholds()
	}
	cfg.TeamIDs = cleanList(cfg.TeamIDs)
	cfg.RunLabel, cfg.FromEmail = strings.TrimSpace(cfg.RunLabel), strings.TrimSpace(cfg.FromEmail)
	action := "drill start"
	if req.Simulate {
		req.DryRun = true // a mock drill never creates anything
	}
	switch {
	case req.Simulate:
		action = "mock drill"
	case req.DryRun:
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
	if cfg.PhaseSize < 0 || cfg.PhaseSize > maxPhaseSize {
		return fmt.Errorf("policies per phase must be between 1 and %d (blank for %d)", maxPhaseSize, e.size)
	}
	if cfg.PhaseCount < 0 || cfg.PhaseCount > maxPhases {
		return fmt.Errorf("the number of phases must be between 1 and %d (blank for as few as possible)", maxPhases)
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
			d.Plan.Overlaps = findOverlaps(d)
			d.Report = buildReport(d, e.now())
		}
		if req.DryRun {
			e.mu.Lock()
			defer e.mu.Unlock()
			apply()
			if req.Simulate {
				simulate(d, e.now())
			}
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

// Rebuild recomputes a drill's report from its saved data. Drills planned
// before escalation rules were recorded get the policies' current rules.
func (e *Engine) Rebuild(ctx context.Context, id string) (err error) {
	if !e.op.TryLock() {
		return errBusy
	}
	defer e.op.Unlock()
	e.mu.Lock()
	d := e.findLocked(id)
	missing := false
	needUsers := false
	needServices := false
	if d != nil {
		for _, ep := range d.Plan.EPs {
			missing = missing || ep.Path == nil
			needServices = needServices || ep.Services == nil
		}
		for _, p := range d.Phases {
			for _, it := range p.Items {
				if g := it.Gathered; g != nil {
					for _, u := range failedNotifyUsers(g.LogEntries) {
						_, ok := g.Users[u]
						needUsers = needUsers || !ok
					}
				}
			}
		}
	}
	e.mu.Unlock()
	if d == nil {
		return errors.New("no such drill")
	}
	defer func() { e.audit(d, 0, e.actor, "report rebuild", "", err, "") }()
	paths := map[string]*EPPath{}
	if missing {
		c, err := e.client()
		if err != nil {
			return err
		}
		all, err := fetchAll[EscalationPolicy](ctx, c, "/escalation_policies", nil, "escalation_policies")
		if err != nil {
			return err
		}
		for _, ep := range all {
			paths[ep.ID] = pathOf(ep)
		}
	}
	var services map[string][]Ref // for drills planned before they were recorded
	if needServices {
		c, err := e.client()
		if err != nil {
			return err
		}
		if services, err = epServices(ctx, c); err != nil {
			return err
		}
	}
	// emails for notification failures gathered before they were kept
	emails := map[*Item]map[string]string{}
	if needUsers {
		c, err := e.client()
		if err != nil {
			return err
		}
		e.mu.Lock()
		var items []*Item
		for _, p := range d.Phases {
			for _, it := range p.Items {
				if it.Gathered != nil {
					items = append(items, it)
				}
			}
		}
		e.mu.Unlock()
		for _, it := range items {
			ids := failedNotifyUsers(it.Gathered.LogEntries)
			if len(ids) == 0 {
				continue
			}
			m, err := userEmails(ctx, c, ids, it.Gathered.Users)
			if err != nil {
				return err
			}
			emails[it] = m
		}
	}
	return e.update(d, func() {
		for _, ep := range d.Plan.EPs {
			if ep.Path == nil {
				ep.Path = paths[ep.EPID]
			}
			if ep.Services == nil && needServices {
				ep.Services = serviceList(services, ep.EPID)
			}
		}
		for it, m := range emails {
			it.Gathered.Users = m
		}
		d.Report = buildReport(d, e.now())
	})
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
	case unaccepted(d.Plan.Overlaps) > 0:
		return fmt.Errorf("%d overlaps still need a decision: accept the policies involved, or remove them from the drill", unaccepted(d.Plan.Overlaps))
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
	if d.Config.ImportedFrom != "" {
		return errors.New("an imported plan keeps its phases: use re-plan only if a slot was missed, or discard it and import again")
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
	// an imported drill only ever re-plans the policies it already has
	if len(ran) == 0 && cfg.ImportedFrom == "" {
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
				cp.FailReason, cp.Phase = reasonOutOfScope, 0
				keep = append(keep, &cp)
			default:
				todo = append(todo, byID[old.EPID])
			}
		}
	}
	plan := Plan{Seed: newSeed(), CreatedAt: e.now(), Changes: d.Plan.Changes}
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
		d.Plan.Overlaps = findOverlaps(d)
		d.Report = buildReport(d, e.now())
	})
}

// StartPhase runs the next planned phase. Once a plan is approved, on-calls are
// not checked again: responders are told they may get several pages at once.
func (e *Engine) StartPhase(ctx context.Context) error { return e.startPhase(ctx, "") }

// StartPhaseLate starts the next phase even though its slot was missed, instead
// of re-planning. Only a missed slot is overridden: a phase that is not open
// yet still waits. The drill stays approved and the later phases keep their slots.
func (e *Engine) StartPhaseLate(ctx context.Context) error { return e.startPhase(ctx, "late") }

// StartPhaseEarly starts the next phase before its slot opens, for example right
// after the previous phase was ended early. Only a slot that is not open yet is
// overridden. On-calls are not checked again, so the people paged are whoever is
// on call now, not necessarily those the plan counted on for the slot.
func (e *Engine) StartPhaseEarly(ctx context.Context) error { return e.startPhase(ctx, "early") }

// ReviewNow ends the running phase early: the wait is cut short and the phase
// is reviewed, resolved and cleaned up now, as it would have been when the
// 90 minutes were up. Responders who had not yet acted show as not reached.
func (e *Engine) ReviewNow() (err error) {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	e.mu.Lock()
	p := d.runningPhase()
	ending := d.Ending
	e.mu.Unlock()
	if p == nil {
		return errors.New("no phase is running")
	}
	defer func() { e.audit(d, p.Number, e.actor, "phase end early", "", err, "") }()
	switch {
	case ending != "":
		return errors.New("the drill is already ending")
	case p.Status == PhaseCreating:
		return errors.New("the phase is still creating its services and incidents: wait until it is waiting for responders")
	case p.Status == PhaseReviewing:
		return errors.New("the phase is already being reviewed")
	}
	if err := e.update(d, func() { p.ReviewNow = true }); err != nil {
		return err
	}
	e.startRunner(d) // wakes the runner out of its wait
	return nil
}

func (e *Engine) startPhase(ctx context.Context, override string) (err error) {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	if d.Status != StatusApproved {
		return fmt.Errorf("no phase can start until the plan is approved (the drill is %s)", d.Status)
	}
	if e.phaseRunning(d) {
		return errors.New("a phase is already running")
	}
	p := d.nextPhase()
	if p == nil {
		return errors.New("no unused escalation policies remain")
	}
	defer func() {
		if err != nil {
			e.audit(d, p.Number, e.actor, "phase start", "", err, "")
		}
	}()
	overridden := ""
	if err := inSlot(p, e.now()); err != nil {
		missed := p.StartBy != nil && e.now().After(*p.StartBy)
		early := p.PlannedStart != nil && e.now().Before(*p.PlannedStart)
		if !(override == "late" && missed) && !(override == "early" && early) {
			return err
		}
		overridden = override // the operator chose to start outside the slot
	}
	c, err := e.client()
	if err != nil {
		return err
	}
	if err := checkUser(ctx, c, d.Config.FromEmail); err != nil {
		return err
	}
	now := e.now()
	err = e.update(d, func() {
		p.Items = []*Item{}
		for _, id := range p.EPIDs {
			ep := d.planEP(id)
			p.Items = append(p.Items, &Item{EPID: ep.EPID, EPName: ep.Name, TeamID: ep.TeamID, TeamName: ep.TeamName, ServiceName: ep.ServiceName})
		}
		p.Overlaps = nil
		for _, o := range d.Plan.Overlaps {
			if o.Phase == p.Number {
				p.Overlaps = append(p.Overlaps, o)
			}
		}
		p.StartedAt, d.Error = &now, ""
		p.LateStart, p.EarlyStart = overridden == "late", overridden == "early"
		p.Status = PhaseCreating
		if len(p.Items) == 0 {
			p.Status, p.EndedAt = PhaseDone, &now
		}
		d.Plan.Overlaps = findOverlaps(d) // the started phase leaves the list
		d.Report = buildReport(d, now)
	})
	if err != nil {
		return err
	}
	detail := fmt.Sprintf("%d escalation policies", len(p.Items))
	switch overridden {
	case "late":
		detail += fmt.Sprintf("; started late, the slot ended %s", stamp(p.StartBy))
	case "early":
		detail += fmt.Sprintf("; started early, the slot opens %s", stamp(p.PlannedStart))
	}
	e.audit(d, p.Number, e.actor, "phase start", "", nil, detail)
	if len(p.Items) > 0 {
		e.startRunner(d)
	}
	return nil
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
