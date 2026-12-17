package main

// The Health page: read-only checks of the whole PagerDuty account (not limited
// to the teams chosen for readiness) and of how ServiceNow records map to
// PagerDuty. Nothing here changes PagerDuty or ServiceNow.

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	secPaging = "Paging safety"
	secConfig = "Configuration hygiene"
	secSNow   = "ServiceNow mapping"
	secLive   = "Live operations"

	onCallHorizon  = 14 * 24 * time.Hour // how far ahead on-calls are checked
	staleTriggered = 30 * time.Minute    // a triggered incident older than this is a problem
	analyticsDays  = 30
	maxHealthItems = 2000 // listed per check; the count is always complete
)

var healthSections = []string{secPaging, secConfig, secSNow, secLive}

type HealthItem struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
	URL    string `json:"url"`
}

// Check is one test with the items that failed it.
type Check struct {
	ID         string       `json:"id"`
	Section    string       `json:"section"`
	Title      string       `json:"title"`
	Definition string       `json:"definition"`
	Total      int          `json:"total"`
	Failing    int          `json:"failing"`
	Pct        *float64     `json:"pct"`    // share that passes; nil when nothing was checked
	Status     string       `json:"status"` // green, amber, red, na or info
	Note       string       `json:"note,omitempty"`
	Delta      *int         `json:"delta,omitempty"` // change in Failing since the previous run
	Items      []HealthItem `json:"items"`
}

type SectionRow struct {
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Pct    *float64 `json:"pct"`
}

type HealthReport struct {
	GeneratedAt time.Time    `json:"generated_at"`
	RedBelow    float64      `json:"red_below"`
	AmberBelow  float64      `json:"amber_below"`
	Overall     string       `json:"overall"`
	Score       *float64     `json:"score"` // mean pass rate of the scored checks
	Sections    []SectionRow `json:"sections"`
	Checks      []Check      `json:"checks"`
	Warnings    []string     `json:"warnings"` // data that could not be read
}

// newCheck builds a scored check from its counts and failing items.
func newCheck(st Settings, id, section, title, def string, total int, failing []HealthItem) Check {
	c := Check{ID: id, Section: section, Title: title, Definition: def, Total: total, Failing: len(failing), Items: failing}
	if len(c.Items) > maxHealthItems {
		c.Items = c.Items[:maxHealthItems]
	}
	if c.Items == nil {
		c.Items = []HealthItem{}
	}
	if total > 0 {
		p := pct1(float64(total-len(failing)), float64(total))
		c.Pct = &p
	}
	c.Status = statusOf(st, pctOf(float64(total-len(failing)), float64(total)), float64(total))
	if c.Status == "green" && len(failing) > 0 {
		c.Status = "amber" // anything failing is never green
	}
	return c
}

func infoCheck(id, section, title, def, note string, items []HealthItem) Check {
	if items == nil {
		items = []HealthItem{}
	}
	return Check{ID: id, Section: section, Title: title, Definition: def, Status: "info", Note: note, Items: items}
}

func naCheck(id, section, title, def, why string) Check {
	return Check{ID: id, Section: section, Title: title, Definition: def, Status: "na", Note: why, Items: []HealthItem{}}
}

var statusRank = map[string]int{"red": 3, "amber": 2, "green": 1}

// summarise fills in the sections, the overall status and the score.
func (r *HealthReport) summarise() {
	r.Sections = nil
	var all []float64
	worst := ""
	for _, name := range healthSections {
		row := SectionRow{Name: name, Status: "na"}
		var sum float64
		n := 0
		for _, c := range r.Checks {
			if c.Section != name || c.Pct == nil {
				continue
			}
			if statusRank[c.Status] > statusRank[row.Status] {
				row.Status = c.Status
			}
			sum += *c.Pct
			n++
		}
		if n > 0 {
			p := round1(sum / float64(n))
			row.Pct = &p
			all = append(all, p)
			if statusRank[row.Status] > statusRank[worst] {
				worst = row.Status
			}
		}
		r.Sections = append(r.Sections, row)
	}
	r.Overall = "na"
	if worst != "" {
		r.Overall = worst
		var sum float64
		for _, c := range r.Checks {
			if c.Pct != nil {
				sum += *c.Pct
			}
		}
		n := 0
		for _, c := range r.Checks {
			if c.Pct != nil {
				n++
			}
		}
		s := round1(sum / float64(n))
		r.Score = &s
	}
}

// ---- reading PagerDuty (GET only, apart from the two analytics queries) ----

type hUser struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Email   string      `json:"email"`
	HTMLURL string      `json:"html_url"`
	Rules   []NotifRule `json:"notification_rules"`
}

type hIncident struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	Service   Ref       `json:"service"`
}

type analyticsRow struct {
	ServiceID    string  `json:"service_id"`
	ServiceName  string  `json:"service_name"`
	Count        int     `json:"total_incident_count"`
	MeanFirstAck float64 `json:"mean_seconds_to_first_ack"`
	MeanResolve  float64 `json:"mean_seconds_to_resolve"`
}

type pdSnapshot struct {
	Now       time.Time
	Until     time.Time
	Users     []hUser
	Teams     []Team
	Members   map[string][]Member
	Services  []Service
	EPs       []EscalationPolicy
	OnCalls   []Oncall
	Triggered []hIncident
	Overall   *analyticsRow // the account over the last analyticsDays days
	Noisy     []analyticsRow
	Warnings  []string
}

// collectPD reads everything the checks need. The core data must load; the
// incident and analytics data is optional and only adds a warning if missing.
func collectPD(ctx context.Context, c *Client, now time.Time, logf func(string)) (*pdSnapshot, error) {
	s := &pdSnapshot{Now: now, Until: now.Add(onCallHorizon), Members: map[string][]Member{}}
	var err error
	step := func(what string, f func() error) bool {
		logf("Reading " + what + "…")
		if e := f(); e != nil {
			err = fmt.Errorf("%s: %w", what, e)
			return false
		}
		return true
	}
	ok := step("users", func() (e error) {
		s.Users, e = fetchAll[hUser](ctx, c, "/users", url.Values{"include[]": {"notification_rules"}}, "users")
		return
	}) && step("teams", func() (e error) { s.Teams, e = fetchAll[Team](ctx, c, "/teams", nil, "teams"); return }) &&
		step("services", func() (e error) {
			s.Services, e = fetchAll[Service](ctx, c, "/services", url.Values{"include[]": {"integrations"}}, "services")
			return
		}) &&
		step("escalation policies", func() (e error) {
			s.EPs, e = fetchAll[EscalationPolicy](ctx, c, "/escalation_policies", nil, "escalation_policies")
			return
		}) &&
		step("on-calls for the next 14 days", func() (e error) {
			q := url.Values{"since": {now.UTC().Format(time.RFC3339)}, "until": {s.Until.UTC().Format(time.RFC3339)}}
			s.OnCalls, e = fetchAll[Oncall](ctx, c, "/oncalls", q, "oncalls")
			return
		})
	if !ok {
		return nil, err
	}
	logf(fmt.Sprintf("Reading the members of %d teams…", len(s.Teams)))
	if err := readMembers(ctx, c, s); err != nil {
		return nil, fmt.Errorf("team members: %w", err)
	}
	logf("Reading open incidents…")
	inc, e := fetchAll[hIncident](ctx, c, "/incidents", url.Values{"statuses[]": {"triggered"}}, "incidents")
	if e != nil {
		s.Warnings = append(s.Warnings, "Open incidents could not be read: "+e.Error())
	}
	s.Triggered = inc
	logf("Reading incident analytics…")
	s.readAnalytics(ctx, c)
	return s, nil
}

func readMembers(ctx context.Context, c *Client, s *pdSnapshot) error {
	var mu sync.Mutex
	var first error
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, t := range s.Teams {
		wg.Add(1)
		sem <- struct{}{}
		go func(t Team) {
			defer wg.Done()
			defer func() { <-sem }()
			m, err := fetchAll[Member](ctx, c, "/teams/"+url.PathEscape(t.ID)+"/members", nil, "members")
			mu.Lock()
			defer mu.Unlock()
			if err != nil && first == nil {
				first = err
			}
			s.Members[t.ID] = m
		}(t)
	}
	wg.Wait()
	return first
}

// readAnalytics asks PagerDuty's analytics for the account totals and the
// busiest services. These are read queries sent as POST, as that API requires.
func (s *pdSnapshot) readAnalytics(ctx context.Context, c *Client) {
	body := map[string]any{"filters": map[string]any{
		"created_at_start": s.Now.AddDate(0, 0, -analyticsDays).UTC().Format(time.RFC3339),
		"created_at_end":   s.Now.UTC().Format(time.RFC3339)}}
	var all struct {
		Data []analyticsRow `json:"data"`
	}
	if err := c.do(ctx, "POST", "/analytics/metrics/incidents/all", nil, "", body, &all); err != nil {
		s.Warnings = append(s.Warnings, "Incident analytics are not available: "+err.Error())
		return
	}
	if len(all.Data) > 0 {
		s.Overall = &all.Data[0]
	}
	var svc struct {
		Data []analyticsRow `json:"data"`
	}
	if err := c.do(ctx, "POST", "/analytics/metrics/incidents/services", nil, "", body, &svc); err != nil {
		s.Warnings = append(s.Warnings, "Per-service analytics are not available: "+err.Error())
		return
	}
	sort.Slice(svc.Data, func(i, j int) bool { return svc.Data[i].Count > svc.Data[j].Count })
	s.Noisy = svc.Data
}

// ---- the checks on PagerDuty ----

func lcase(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func hours(d time.Duration) string { return fmt.Sprintf("%.1f h", d.Hours()) }

// highUrgencyMethods counts the distinct contact methods a user's high urgency
// notification rules use; a method turned off does not count.
func highUrgencyMethods(u hUser) int {
	seen := map[string]bool{}
	for _, r := range u.Rules {
		if r.Urgency != "high" || r.ContactMethod.ID == "" {
			continue
		}
		if e := r.ContactMethod.Enabled; e != nil && !*e {
			continue
		}
		seen[r.ContactMethod.ID] = true
	}
	return len(seen)
}

func pdChecks(s *pdSnapshot, st Settings) []Check {
	loc, err := time.LoadLocation(st.TimeZone)
	if err != nil {
		loc = time.UTC
	}
	var out []Check

	// who is on call, and when each policy has someone at its first level
	onCall := map[string]bool{}
	level1 := map[string][]span{}
	window := span{s.Now, s.Until}
	for _, o := range s.OnCalls {
		if o.User.ID != "" {
			onCall[o.User.ID] = true
		}
		if o.Level != 1 {
			continue
		}
		sp := span{window.s, window.e} // a direct user target has no start or end
		if o.Start != nil {
			sp.s = *o.Start
		}
		if o.End != nil {
			sp.e = *o.End
		}
		level1[o.EscalationPolicy.ID] = append(level1[o.EscalationPolicy.ID], sp)
	}
	used := map[string]int{} // services per escalation policy
	for _, sv := range s.Services {
		used[sv.EscalationPolicy.ID]++
	}
	var inUse []EscalationPolicy
	for _, ep := range s.EPs {
		if used[ep.ID] > 0 {
			inUse = append(inUse, ep)
		}
	}

	// paging safety
	var noOne, gapped []HealthItem
	for _, ep := range inUse {
		cov := mergeSpans(level1[ep.ID])
		now := span{s.Now, s.Now.Add(time.Second)}
		if len(gaps(now, cov)) > 0 {
			noOne = append(noOne, HealthItem{ep.Name, "nobody is on call at the first level right now", ep.HTMLURL})
		}
		if g := gaps(window, cov); len(g) > 0 {
			var total time.Duration
			for _, x := range g {
				total += x.e.Sub(x.s)
			}
			detail := fmt.Sprintf("%d gap(s) at the first level, %s in total; first from %s to %s", len(g), hours(total), g[0].s.In(loc).Format("01-02 15:04"), g[0].e.In(loc).Format("01-02 15:04"))
			gapped = append(gapped, HealthItem{ep.Name, detail, ep.HTMLURL})
		}
	}
	out = append(out,
		newCheck(st, "pd.oncall_now", secPaging, "Policies in use with someone on call now",
			"Escalation policies used by at least one service that have a person on call at the first level right now.", len(inUse), noOne),
		newCheck(st, "pd.oncall_gaps", secPaging, "Policies in use with no gap at the first level (next 14 days)",
			"Escalation policies used by at least one service whose first level is covered, without a gap, for the next 14 days.", len(inUse), gapped))

	byID := map[string]hUser{}
	for _, u := range s.Users {
		byID[u.ID] = u
	}
	var weak []HealthItem
	total := 0
	for id := range onCall {
		u, ok := byID[id]
		if !ok {
			continue
		}
		total++
		if n := highUrgencyMethods(u); n < 2 {
			weak = append(weak, HealthItem{u.Name, fmt.Sprintf("%d contact method(s) used in high urgency notifications; %s", n, u.Email), u.HTMLURL})
		}
	}
	sort.Slice(weak, func(i, j int) bool { return weak[i].Name < weak[j].Name })
	out = append(out, newCheck(st, "pd.oncall_contacts", secPaging, "On-call users reachable by at least 2 contact methods",
		"Users on call in the next 14 days with at least two different contact methods (not turned off) in their high urgency notification rules.", total, weak))

	// configuration hygiene
	var thin []HealthItem
	for _, t := range s.Teams {
		m := s.Members[t.ID]
		managers := 0
		for _, x := range m {
			if x.Role == "manager" {
				managers++
			}
		}
		if len(m) < 2 || managers < 1 {
			thin = append(thin, HealthItem{t.Name, fmt.Sprintf("%d member(s), %d manager(s)", len(m), managers), t.HTMLURL})
		}
	}
	out = append(out, newCheck(st, "pd.team_size", secConfig, "Teams with at least 2 members and a manager",
		"Teams with two or more members, at least one of whom has the manager role on the team.", len(s.Teams), thin))

	var idle []HealthItem
	for _, ep := range s.EPs {
		if used[ep.ID] == 0 {
			idle = append(idle, HealthItem{ep.Name, "no service uses this policy", ep.HTMLURL})
		}
	}
	out = append(out, newCheck(st, "pd.unused_eps", secConfig, "Escalation policies used by a service",
		"Escalation policies that at least one service uses.", len(s.EPs), idle))

	var single []HealthItem
	for _, ep := range inUse {
		if len(ep.Rules) == 1 {
			single = append(single, HealthItem{ep.Name, "only one escalation level", ep.HTMLURL})
		}
	}
	out = append(out, newCheck(st, "pd.single_level", secConfig, "Policies in use with more than one level",
		"Escalation policies used by a service that have more than one escalation level (repeating does not count).", len(inUse), single))

	// live operations
	var stale []HealthItem
	for _, in := range s.Triggered {
		if age := s.Now.Sub(in.CreatedAt); age > staleTriggered {
			stale = append(stale, HealthItem{in.Title, fmt.Sprintf("%s, triggered %s ago and not acknowledged", in.Service.Summary, strings.TrimSuffix(age.Round(time.Minute).String(), "0s")), in.HTMLURL})
		}
	}
	out = append(out, newCheck(st, "pd.stale_triggered", secLive, "Triggered incidents acknowledged within 30 minutes",
		"Incidents that are still triggered (not acknowledged), counted as failing once older than 30 minutes.", len(s.Triggered), stale))
	if s.Overall != nil {
		note := fmt.Sprintf("last %d days: %d incidents, mean time to acknowledge %.1f min, mean time to resolve %.1f h", analyticsDays, s.Overall.Count, s.Overall.MeanFirstAck/60, s.Overall.MeanResolve/3600)
		out = append(out, infoCheck("pd.mtta_mttr", secLive, "Mean time to acknowledge and resolve", "From PagerDuty analytics, all incidents of the last 30 days.", note, nil))
	}
	if len(s.Noisy) > 0 {
		var items []HealthItem
		for i, r := range s.Noisy {
			if i == 10 {
				break
			}
			items = append(items, HealthItem{r.ServiceName, fmt.Sprintf("%d incidents in %d days", r.Count, analyticsDays), ""})
		}
		out = append(out, infoCheck("pd.noisy", secLive, "Busiest services", "The ten services with the most incidents in the last 30 days.", "", items))
	}
	return out
}

// RunHealth reads PagerDuty and ServiceNow and builds the report.
func RunHealth(ctx context.Context, st Settings, pd *Client, sn SNowConfig, now time.Time, logf func(string)) (*HealthReport, error) {
	snap, err := collectPD(ctx, pd, now, logf)
	if err != nil {
		return nil, err
	}
	rep := &HealthReport{GeneratedAt: now, RedBelow: st.RedBelow, AmberBelow: st.AmberBelow, Warnings: snap.Warnings, Checks: pdChecks(snap, st)}
	rep.Checks = append(rep.Checks, snowChecks(ctx, st, sn, snap, logf)...)
	sort.SliceStable(rep.Checks, func(i, j int) bool { return sectionIndex(rep.Checks[i].Section) < sectionIndex(rep.Checks[j].Section) })
	rep.summarise()
	return rep, nil
}

func sectionIndex(s string) int {
	for i, n := range healthSections {
		if n == s {
			return i
		}
	}
	return len(healthSections)
}
