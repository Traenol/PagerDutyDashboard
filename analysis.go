package main

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type Table struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
}

type Metric struct {
	Key        string  `json:"key"`
	Name       string  `json:"name"`
	Definition string  `json:"definition"`
	Pct        float64 `json:"pct"`
	Num        float64 `json:"num"`
	Den        float64 `json:"den"`
	Unit       string  `json:"unit"`
	Info       bool    `json:"info"`   // informational: no percentage or colour
	Status     string  `json:"status"` // red | amber | green | na
	Note       string  `json:"note"`
	Tables     []Table `json:"tables"`
	// Reviews, when set, lines up with the rows of Tables[0] (manual review).
	Reviews        []ReviewRow `json:"reviews,omitempty"`
	rawNum, rawDen float64     // unrounded Num and Den, for review adjustments
}

type Report struct {
	GeneratedAt string   `json:"generated_at"`
	TimeZone    string   `json:"time_zone"`
	Window      string   `json:"window"`
	Counts      []string `json:"counts"`
	Metrics     []Metric `json:"metrics"`
	// escalation policies on in-scope teams that no in-scope service uses
	Serviceless []ServicelessEP `json:"serviceless"`
	// the exclusion settings the run used, for the export's Exclusions sheet
	Exclusions []Exclusion `json:"exclusions"`
	RedBelow   float64     `json:"red_below"`
	AmberBelow float64     `json:"amber_below"`
	// for the burndown history: the day it ran and the season it covers
	Day         string `json:"day"`          // YYYY-MM-DD in TimeZone
	SeasonStart string `json:"season_start"` // MM-DD-YYYY
	TargetDate  string `json:"target_date"`  // MM-DD-YYYY
}

type ServicelessEP struct {
	EPID     string `json:"ep_id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	TeamID   string `json:"team_id"`
	TeamName string `json:"team_name"`
	Reason   string `json:"reason"`
	Included bool   `json:"included"` // chosen in Settings: counted in all metrics
}

// ---- time spans ----

type span struct{ s, e time.Time }

func mergeSpans(in []span) []span {
	sp := make([]span, 0, len(in))
	for _, x := range in {
		if x.e.After(x.s) {
			sp = append(sp, x)
		}
	}
	sort.Slice(sp, func(i, j int) bool { return sp[i].s.Before(sp[j].s) })
	var out []span
	for _, x := range sp {
		if n := len(out); n > 0 && !x.s.After(out[n-1].e) {
			if x.e.After(out[n-1].e) {
				out[n-1].e = x.e
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

func clip(sp []span, r span) []span {
	var out []span
	for _, x := range sp {
		if x.s.Before(r.s) {
			x.s = r.s
		}
		if x.e.After(r.e) {
			x.e = r.e
		}
		if x.e.After(x.s) {
			out = append(out, x)
		}
	}
	return out
}

func hoursOf(sp []span) float64 {
	var h float64
	for _, x := range sp {
		h += x.e.Sub(x.s).Hours()
	}
	return h
}

// gaps returns the parts of req not covered by cov (cov must be merged).
func gaps(req span, cov []span) []span {
	var out []span
	cur := req.s
	for _, c := range clip(cov, req) {
		if c.s.After(cur) {
			out = append(out, span{cur, c.s})
		}
		if c.e.After(cur) {
			cur = c.e
		}
	}
	if req.e.After(cur) {
		out = append(out, span{cur, req.e})
	}
	return out
}

// pastAsCovered returns cov with everything from the season start up to now
// added: a gap that is over can no longer be fixed, so it is neither counted
// against coverage nor listed. cov itself is not changed.
func pastAsCovered(cov []span, seasonStart, now time.Time) []span {
	out := append([]span(nil), cov...)
	if now.After(seasonStart) {
		out = append(out, span{seasonStart, now})
	}
	return mergeSpans(out)
}

func pctOf(num, den float64) float64 {
	if den == 0 {
		return 0
	}
	return num / den * 100
}

// pct1 is num/den as a percentage to one decimal that never reads 100 while
// anything is missing: 99.97% shows as 99.9%, not 100.0%.
func pct1(num, den float64) float64 {
	p := round1(pctOf(num, den))
	if p >= 100 && num < den-0.001 { // the same tolerance as the coverage checks; it absorbs float error
		return 99.9
	}
	return p
}

// capPct rounds a percentage to one decimal without reaching 100 unless it is
// 100: 99.97 shows as 99.9.
func capPct(p float64) float64 {
	r := round1(p)
	if r >= 100 && p < 100-1e-9 {
		return 99.9
	}
	return r
}

func statusOf(s Settings, pct, den float64) string {
	switch {
	case den == 0:
		return "na"
	case pct < s.RedBelow:
		return "red"
	case pct < s.AmberBelow:
		return "amber"
	}
	return "green"
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

const dateLayout = "01-02-2006" // MM-DD-YYYY

func parseDate(v string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation(dateLayout, strings.TrimSpace(v), loc)
	if err != nil {
		return t, fmt.Errorf("invalid date %q: use MM-DD-YYYY", v)
	}
	return t, nil
}

type resolvedWindow struct {
	Name string
	span
}

// resolveDates parses the MM-DD-YYYY settings. The season runs from the start
// of season_start through the end of target_date; each holiday window runs
// from the start of its first day through the end of its last day. Windows are
// limited to the season: one that only partly overlaps it is trimmed, and one
// entirely outside it is left out.
func resolveDates(s Settings, loc *time.Location) (seasonStart, targetEnd time.Time, wins []resolvedWindow, err error) {
	t, err := parseDate(s.TargetDate, loc)
	if err != nil {
		return
	}
	targetEnd = t.AddDate(0, 0, 1)
	if seasonStart, err = parseDate(s.SeasonStart, loc); err != nil {
		return
	}
	if !seasonStart.Before(targetEnd) {
		err = fmt.Errorf("season start must be before the target date")
		return
	}
	for _, w := range s.HolidayWindows {
		st, e1 := parseDate(w.Start, loc)
		en, e2 := parseDate(w.End, loc)
		if e1 != nil || e2 != nil || en.Before(st) {
			err = fmt.Errorf("invalid holiday window %q: dates must be MM-DD-YYYY with end on or after start", w.Name)
			return
		}
		for _, in := range clip([]span{{st, en.AddDate(0, 0, 1)}}, span{seasonStart, targetEnd}) {
			wins = append(wins, resolvedWindow{w.Name, in})
		}
	}
	return
}

// ---- analysis ----

type policyData struct {
	ep        EscalationPolicy
	users     map[int]map[string]bool // level -> eligible user ids
	l1        []span
	l1Sched   map[string]string // v3 schedule id -> name at level 1
	l1URL     map[string]string // v3 schedule id -> html_url
	schedCov  map[string][]span // schedule id -> level-1 spans of eligible users
	services  []Service
	l1Covered bool
	// teamOnly is set for a policy without an in-scope service that was chosen
	// to be counted: its team stands in for a service.
	teamOnly []Ref
}

func Analyze(ctx context.Context, s Settings, apiKey string, logf func(string)) (*Report, error) {
	loc, err := time.LoadLocation(s.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("invalid time zone %q: %w", s.TimeZone, err)
	}
	now := time.Now().In(loc)
	seasonStart, targetEnd, wins, err := resolveDates(s, loc)
	if err != nil {
		return nil, err
	}
	c := NewClient(apiKey)
	exUsers, exTeams, exSvcs := toSet(s.ExcludedUsers), toSet(s.ExcludedTeams), toSet(s.ExcludedServices)
	exRoles := toSet(s.ExcludedRoles)
	fmtT := func(t time.Time) string { return t.In(loc).Format("01-02-2006 15:04 MST") }

	logf("Loading users and notification rules…")
	q := url.Values{"include[]": {"notification_rules", "contact_methods"}}
	allUsers, err := fetchAll[User](ctx, c, "/users", q, "users")
	if err != nil {
		return nil, err
	}
	logf(fmt.Sprintf("  %d users", len(allUsers)))

	logf("Loading teams…")
	allTeams, err := fetchAll[Team](ctx, c, "/teams", nil, "teams")
	if err != nil {
		return nil, err
	}
	// An include list narrows scope to just those teams; excluded IDs still win.
	includeOnly := len(s.IncludedTeams) > 0
	incTeams := toSet(s.IncludedTeams)
	if includeOnly {
		for _, t := range allTeams {
			if !incTeams[t.ID] {
				exTeams[t.ID] = true
			}
		}
	}
	var teams []Team
	for _, t := range allTeams {
		if !exTeams[t.ID] {
			teams = append(teams, t)
		}
	}
	logf(fmt.Sprintf("  %d teams (%d after exclusions)", len(allTeams), len(teams)))

	logf("Loading team memberships…")
	members := make([][]Member, len(teams))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for i, t := range teams {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			m, e := fetchAll[Member](ctx, c, "/teams/"+id+"/members", nil, "members")
			mu.Lock()
			defer mu.Unlock()
			if e != nil && firstErr == nil {
				firstErr = e
			}
			members[i] = m
		}(i, t.ID)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	logf("Loading services and escalation policies…")
	allSvcs, err := fetchAll[Service](ctx, c, "/services", url.Values{"include[]": {"teams"}}, "services")
	if err != nil {
		return nil, err
	}
	eps, err := fetchAll[EscalationPolicy](ctx, c, "/escalation_policies", nil, "escalation_policies")
	if err != nil {
		return nil, err
	}
	epByID := map[string]EscalationPolicy{}
	for _, e := range eps {
		epByID[e.ID] = e
	}

	// --- users ---
	userByID := map[string]User{}
	eligible := map[string]bool{} // exists, not excluded, role allowed
	for _, u := range allUsers {
		userByID[u.ID] = u
		if !exUsers[u.ID] && !exRoles[u.Role] {
			eligible[u.ID] = true
		}
	}
	// manager emails per team (team role "manager"; excluded users never listed)
	teamMgrs := map[string][]string{}
	for i, t := range teams {
		for _, m := range members[i] {
			if m.Role != "manager" || exUsers[m.User.ID] {
				continue
			}
			if u, ok := userByID[m.User.ID]; ok && u.Email != "" {
				teamMgrs[t.ID] = append(teamMgrs[t.ID], u.Email)
			}
		}
	}

	// ServiceNow manager list, when present, replaces the PagerDuty team-role managers
	if sn, found, path, err := loadManagerList(exUsers); err != nil {
		return nil, err
	} else if found {
		teamMgrs = sn
		missing := 0
		for _, t := range teams {
			if len(sn[t.ID]) == 0 {
				missing++
			}
		}
		logf(fmt.Sprintf("Manager emails from %s (%d teams listed; %d in-scope teams have no manager there)", path, len(sn), missing))
	} else {
		logf("No " + managerListFile + " found: using PagerDuty team-role managers for manager emails")
	}

	// --- Metric 1: Notification readiness ---
	qualifying := func(u User) []string {
		var out []string
		seen := map[string]bool{}
		for _, r := range u.Rules {
			if r.Urgency != "high" {
				continue
			}
			var kind string
			switch r.ContactMethod.Type {
			case "sms_contact_method":
				kind = "SMS"
			case "phone_contact_method":
				kind = "Phone"
			case "push_notification_contact_method":
				kind = "Push"
			default:
				continue
			}
			if r.ContactMethod.Enabled != nil && !*r.ContactMethod.Enabled {
				continue
			}
			if !seen[kind] {
				seen[kind] = true
				out = append(out, kind)
			}
		}
		sort.Strings(out)
		return out
	}
	eoTeams := toSet(s.EmailOnlyTeams)
	// respTeams: every responder, with the teams that need SMS/phone/push
	// (email-only teams left out, so a user only on those has none)
	respTeams := responderTeams(teams, members, eligible, eoTeams)
	emailOnlyN := 0
	var respIDs []string
	for id := range respTeams {
		respIDs = append(respIDs, id)
	}
	sort.Slice(respIDs, func(i, j int) bool { return userByID[respIDs[i]].Name < userByID[respIDs[j]].Name })
	nr := Table{Name: "Responders not ready", Columns: []string{"Name", "Email", "Teams", "Reason"}}
	readyN := 0
	for _, id := range respIDs {
		u := userByID[id]
		if len(respTeams[id]) == 0 { // only on email-only teams
			readyN++
			emailOnlyN++
			continue
		}
		if len(qualifying(u)) > 0 {
			readyN++
			continue
		}
		// listed with just the teams that need more than email
		sort.Strings(respTeams[id])
		nr.Rows = append(nr.Rows, []any{u.Name, u.Email, strings.Join(respTeams[id], "; "), notReadyReason(u)})
	}
	m1 := Metric{Key: "notification", Name: "Notification Readiness",
		Definition: "Unique in-scope responders with at least one active high-urgency notification rule using SMS, phone or push. Email-only teams (set in Settings) need no such rule: a responder only on email-only teams counts as ready, and one also on other teams is checked and listed for those other teams only.",
		Num:        float64(readyN), Den: float64(len(respIDs)), Unit: "responders", Tables: []Table{nr}}

	// --- scope services / policies ---
	svcTeams := map[string][]Ref{} // in-scope service -> in-scope teams
	pols := map[string]*policyData{}
	var polOrder []string
	for _, sv := range allSvcs {
		if exSvcs[sv.ID] {
			continue
		}
		var tr []Ref
		for _, r := range sv.Teams {
			if !exTeams[r.ID] {
				tr = append(tr, r)
			}
		}
		if len(sv.Teams) > 0 && len(tr) == 0 {
			continue // every team of this service is excluded
		}
		if includeOnly && len(sv.Teams) == 0 {
			continue // no team: cannot belong to an included team
		}
		svcTeams[sv.ID] = tr
		ep, found := epByID[sv.EscalationPolicy.ID]
		if !found {
			continue
		}
		p := pols[ep.ID]
		if p == nil {
			p = &policyData{ep: ep, users: map[int]map[string]bool{}, l1Sched: map[string]string{}, l1URL: map[string]string{}, schedCov: map[string][]span{}}
			pols[ep.ID] = p
			polOrder = append(polOrder, ep.ID)
		}
		p.services = append(p.services, sv)
	}
	teamsOf := func(p *policyData) []Ref {
		if p.teamOnly != nil {
			return p.teamOnly
		}
		seen := map[string]bool{}
		var out []Ref
		for _, sv := range p.services {
			for _, r := range svcTeams[sv.ID] {
				if !seen[r.ID] {
					seen[r.ID] = true
					out = append(out, r)
				}
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Summary < out[j].Summary })
		return out
	}
	teamNames := func(p *policyData) string {
		var n []string
		for _, r := range teamsOf(p) {
			n = append(n, r.Summary)
		}
		return strings.Join(n, "; ")
	}
	mgrsOf := func(refs []Ref) string {
		seen := map[string]bool{}
		var out []string
		for _, r := range refs {
			for _, e := range teamMgrs[r.ID] {
				if k := strings.ToLower(e); !seen[k] {
					seen[k] = true
					out = append(out, e)
				}
			}
		}
		sort.Strings(out)
		return strings.Join(out, "; ")
	}
	managers := func(p *policyData) string { return mgrsOf(teamsOf(p)) }
	svcNames := func(p *policyData) string {
		if p.teamOnly != nil {
			return "(no service: the team counts as one)"
		}
		var n []string
		for _, sv := range p.services {
			n = append(n, sv.Name)
		}
		sort.Strings(n)
		return strings.Join(n, "; ")
	}
	inTeams := map[string]bool{}
	for _, t := range teams {
		inTeams[t.ID] = true
	}
	var extraPols []string // assigned to a team but not used by any in-scope service
	for _, ep := range eps {
		for _, tr := range ep.Teams {
			if inTeams[tr.ID] {
				if pols[ep.ID] == nil {
					pols[ep.ID] = &policyData{ep: ep, users: map[int]map[string]bool{}, l1Sched: map[string]string{}, l1URL: map[string]string{}, schedCov: map[string][]span{}}
					extraPols = append(extraPols, ep.ID)
				}
				break
			}
		}
	}
	// policies without an in-scope service: listed, and counted when chosen
	incEPs := toSet(s.IncludedEPs)
	anyService := map[string]bool{}
	for _, sv := range allSvcs {
		anyService[sv.EscalationPolicy.ID] = true
	}
	var serviceless []ServicelessEP
	var unused []string
	for _, id := range extraPols {
		p := pols[id]
		var tr []Ref
		var names []string
		for _, r := range p.ep.Teams {
			if inTeams[r.ID] {
				tr = append(tr, r)
				names = append(names, r.Summary)
			}
		}
		reason := "No service uses this policy"
		if anyService[id] {
			reason = "Its services are excluded or belong to teams out of scope"
		}
		row := ServicelessEP{EPID: id, Name: p.ep.Name, URL: p.ep.HTMLURL, TeamID: tr[0].ID, TeamName: strings.Join(names, "; "), Reason: reason, Included: incEPs[id]}
		serviceless = append(serviceless, row)
		if row.Included {
			p.teamOnly = tr
			polOrder = append(polOrder, id)
		} else {
			unused = append(unused, id)
		}
	}
	extraPols = unused
	sort.Slice(serviceless, func(i, j int) bool {
		a, b := serviceless[i], serviceless[j]
		if a.TeamName != b.TeamName {
			return a.TeamName < b.TeamName
		}
		return a.Name < b.Name
	})
	// sort policies by team then name so each team's rows sit together
	sort.Slice(polOrder, func(i, j int) bool {
		a, b := pols[polOrder[i]], pols[polOrder[j]]
		if ta, tb := teamNames(a), teamNames(b); ta != tb {
			return ta < tb
		}
		return a.ep.Name < b.ep.Name
	})
	logf(fmt.Sprintf("In scope: %d services, %d escalation policies (%d of %d policies without a service included)", len(svcTeams), len(polOrder), len(serviceless)-len(extraPols), len(serviceless)))

	// weight is how many services need a policy's coverage; a chosen policy
	// without one counts its team as a single service
	weight := func(p *policyData) float64 {
		if p.teamOnly != nil {
			return 1
		}
		return float64(len(p.services))
	}

	// --- on-call data (v3 schedules + direct user targets) ---
	qStart := seasonStart
	qRange := span{qStart, targetEnd}
	for _, p := range pols {
		for i, r := range p.ep.Rules {
			lvl := i + 1
			for _, t := range r.Targets {
				switch t.Type {
				case "user_reference":
					if eligible[t.ID] {
						addUser(p.users, lvl, t.ID)
						if lvl == 1 {
							p.l1 = append(p.l1, qRange)
						}
					}
				case "schedule_v3_reference":
					if lvl == 1 {
						p.l1Sched[t.ID] = t.Summary
						p.l1URL[t.ID] = t.HTMLURL
					}
				}
			}
		}
	}
	logf(fmt.Sprintf("Loading on-call data %s → %s …", fmtT(qStart), fmtT(targetEnd)))
	ids := append(append([]string(nil), polOrder...), extraPols...)
	var batches [][]string
	for len(ids) > 0 {
		n := 20
		if len(ids) < n {
			n = len(ids)
		}
		batches = append(batches, ids[:n])
		ids = ids[n:]
	}
	var oncalls []Oncall
	for _, b := range batches {
		wg.Add(1)
		go func(b []string) {
			defer wg.Done()
			qq := url.Values{"escalation_policy_ids[]": b, "since": {qStart.UTC().Format(time.RFC3339)}, "until": {targetEnd.UTC().Format(time.RFC3339)}}
			o, e := fetchAll[Oncall](ctx, c, "/oncalls", qq, "oncalls")
			mu.Lock()
			defer mu.Unlock()
			if e != nil && firstErr == nil {
				firstErr = e
			}
			oncalls = append(oncalls, o...)
		}(b)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	logf(fmt.Sprintf("  %d on-call entries", len(oncalls)))
	for _, o := range oncalls {
		p := pols[o.EscalationPolicy.ID]
		if p == nil || !eligible[o.User.ID] {
			continue
		}
		if o.Schedule != nil && o.Schedule.Type != "schedule_v3_reference" {
			continue // v3 schedules only
		}
		sp := span{qRange.s, qRange.e}
		if o.Start != nil {
			sp.s = *o.Start
		}
		if o.End != nil {
			sp.e = *o.End
		}
		if !sp.e.After(qRange.s) || !sp.s.Before(qRange.e) {
			continue
		}
		addUser(p.users, o.Level, o.User.ID)
		if o.Level == 1 {
			p.l1 = append(p.l1, sp)
			if o.Schedule != nil {
				if _, ok := p.l1Sched[o.Schedule.ID]; !ok {
					p.l1Sched[o.Schedule.ID] = o.Schedule.Summary
					p.l1URL[o.Schedule.ID] = o.Schedule.HTMLURL
				}
			}
		}
	}
	for _, p := range pols {
		p.l1 = mergeSpans(clip(p.l1, qRange))
	}

	fmtGaps := func(g []span) string {
		const maxShown = 40
		var parts []string
		for i, x := range g {
			if i == maxShown {
				parts = append(parts, fmt.Sprintf("… and %d more", len(g)-maxShown))
				break
			}
			a, b := x.s.In(loc), x.e.In(loc)
			if a.YearDay() == b.YearDay() && a.Year() == b.Year() {
				parts = append(parts, a.Format("01-02-2006 15:04")+" – "+b.Format("15:04"))
			} else {
				parts = append(parts, a.Format("01-02-2006 15:04")+" – "+b.Format("01-02-2006 15:04"))
			}
		}
		return strings.Join(parts, "; ")
	}
	gapCol := "Gaps (" + s.TimeZone + ")"

	// redundancy applies the Escalation Redundancy rule to one policy.
	redundancy := func(p *policyData) (ok bool, uniqN, lvls int, reason string) {
		uniq := map[string]bool{}
		for _, us := range p.users {
			if len(us) > 0 {
				lvls++
			}
			for u := range us {
				uniq[u] = true
			}
		}
		uniqN = len(uniq)
		switch {
		case uniqN >= 2 && lvls >= 2:
			ok = true
		case uniqN == 0:
			reason = "No eligible users on any level: add at least 2 different users across 2 escalation levels"
		case uniqN == 1:
			reason = "Only 1 unique eligible user: add a second person"
		default:
			reason = "All eligible users are on a single escalation level: add a second level"
		}
		return
	}

	// --- Metric 2: Escalation redundancy (by policy) ---
	er := Table{Name: "Policies not passing", Columns: []string{"Policy", "URL", "Services", "Teams", "Unique eligible users", "Levels with an eligible user", "Reason", "Manager emails"}}
	erPass := 0
	for _, id := range polOrder {
		p := pols[id]
		ok, uniqN, lvls, reason := redundancy(p)
		if ok {
			erPass++
			continue
		}
		er.Rows = append(er.Rows, []any{p.ep.Name, p.ep.HTMLURL, svcNames(p), teamNames(p), uniqN, lvls, reason, managers(p)})
	}
	m2 := Metric{Key: "escalation", Name: "Escalation Redundancy",
		Definition: "Escalation policies with at least 2 unique eligible users spanning at least 2 escalation levels (direct targets plus users on call at each level during the window).",
		Num:        float64(erPass), Den: float64(len(polOrder)), Unit: "policies", Tables: []Table{er}}

	// --- Metric 3: Holiday coverage (hours, policy × window) ---
	hp := Table{Name: "Holiday windows below 100%", Columns: []string{"Policy", "URL", "Services", "Service count", "Teams", "Window", "Required hours", "Staffed hours", "Coverage %", gapCol, "Manager emails"}}
	var reqH, staffH, seasonReq, seasonStaff float64
	holidayReviews := []ReviewRow{}
	season := span{seasonStart, targetEnd}
	for _, id := range polOrder {
		p := pols[id]
		n := weight(p) // every in-scope service on the policy needs the coverage
		l1 := pastAsCovered(p.l1, seasonStart, now)
		seasonReq += n * hoursOf([]span{season})
		seasonStaff += n * hoursOf(clip(l1, season))
		for _, w := range wins {
			r := n * hoursOf([]span{w.span})
			st := n * hoursOf(clip(l1, w.span))
			reqH += r
			staffH += st
			if st < r-0.001 {
				hp.Rows = append(hp.Rows, []any{p.ep.Name, p.ep.HTMLURL, svcNames(p), weight(p), teamNames(p), w.Name, round1(r), round1(st), pct1(st, r), fmtGaps(gaps(w.span, l1)), managers(p)})
				var sids []string
				for sid := range p.l1Sched {
					sids = append(sids, sid)
				}
				sort.Strings(sids)
				// reviewed per policy and window, apart from Schedule Completeness
				holidayReviews = append(holidayReviews, ReviewRow{ID: "holiday:" + p.ep.ID + ":" + w.Name, Status: reviewPending, policy: p.ep.Name + " (" + w.Name + ")", schedules: sids, missing: r - st})
			}
		}
	}
	m3 := Metric{Key: "holiday", Name: "Holiday Coverage",
		Definition: "Level-1 on-call hours staffed ÷ required hours inside the holiday windows, summed over policy × window pairs and weighted by the number of in-scope services on each policy (required = services × holiday hours). Deleted, missing or excluded-role users never count. Time already past counts as staffed: only gaps that are ongoing or still to come are counted and listed.",
		Num:        round1(staffH), Den: round1(reqH), Unit: "hours",
		Note:   fmt.Sprintf("Whole season %s to %s: %.1f%% covered", seasonStart.Format(dateLayout), targetEnd.Add(-time.Second).Format(dateLayout), pct1(seasonStaff, seasonReq)),
		Tables: []Table{hp}, Reviews: holidayReviews, rawNum: staffH, rawDen: reqH}

	// --- Metric 4: Schedule completeness (hours, by policy) ---
	req := span{seasonStart, targetEnd}
	reqHours := hoursOf([]span{req})
	sp := Table{Name: "Policies with level-1 coverage below 100%", Columns: []string{"Policy", "Schedule URL", "Escalation Policy URL", "Services", "Service count", "Teams", "Level-1 v3 schedules", "Required hours", "Covered hours", "Coverage %", gapCol, "Manager emails"}}
	var covAll, reqAll float64
	reviews := []ReviewRow{}
	for _, id := range polOrder {
		p := pols[id]
		n := weight(p) // every in-scope service on the policy needs the coverage
		l1 := pastAsCovered(p.l1, seasonStart, now)
		cov := hoursOf(clip(l1, req))
		reqAll += n * reqHours
		covAll += n * cov
		if cov >= reqHours-0.001 {
			continue
		}
		var sids []string
		for id := range p.l1Sched {
			sids = append(sids, id)
		}
		sort.Slice(sids, func(i, j int) bool {
			if p.l1Sched[sids[i]] != p.l1Sched[sids[j]] {
				return p.l1Sched[sids[i]] < p.l1Sched[sids[j]]
			}
			return sids[i] < sids[j]
		})
		var sn, su []string
		for _, id := range sids {
			sn = append(sn, p.l1Sched[id])
			if u := p.l1URL[id]; u != "" {
				su = append(su, u)
			}
		}
		sched := strings.Join(sn, "; ")
		if sched == "" {
			sched = "(none: no v3 schedule or user at level 1)"
		}
		sp.Rows = append(sp.Rows, []any{p.ep.Name, strings.Join(su, "; "), p.ep.HTMLURL, svcNames(p), weight(p), teamNames(p), sched, round1(n * reqHours), round1(n * cov), pct1(cov, reqHours), fmtGaps(gaps(req, l1)), managers(p)})
		reviews = append(reviews, ReviewRow{ID: p.ep.ID, Status: reviewPending, policy: p.ep.Name, schedules: sids, missing: n * (reqHours - cov)})
	}
	m4 := Metric{Key: "completeness", Name: "Schedule Completeness",
		Definition: "Covered ÷ required level-1 on-call hours (an active, non-deleted eligible user on call at level 1), from the season start through the target date, summed over in-scope policies and weighted by the number of in-scope services on each policy (required = services × hours in window). v3 schedules only. Time already past counts as covered: only gaps that are ongoing or still to come are counted and listed.",
		Num:        round1(covAll), Den: round1(reqAll), Unit: "hours",
		Note:   fmt.Sprintf("Required window %s → %s", fmtT(req.s), fmtT(req.e)),
		Tables: []Table{sp}, Reviews: reviews, rawNum: covAll, rawDen: reqAll}

	// --- Team readiness (share of teams fully ready, composite score per team) ---
	capNames := func(n []string, max int) string {
		sort.Strings(n)
		if len(n) > max {
			return strings.Join(n[:max], ", ") + fmt.Sprintf(" and %d more", len(n)-max)
		}
		return strings.Join(n, ", ")
	}
	type teamRow struct {
		score float64
		name  string
		row   []any
	}
	var trows []teamRow
	for i, t := range teams {
		resp, mgr := 0, 0
		teamMember := map[string]bool{}
		var mgrEmails []string
		for _, m := range members[i] {
			if !eligible[m.User.ID] || m.Role == "observer" {
				continue
			}
			resp++
			teamMember[m.User.ID] = true
			if m.Role == "manager" {
				mgr++
			}
		}
		for _, e := range teamMgrs[t.ID] {
			mgrEmails = append(mgrEmails, e)
		}
		sort.Strings(mgrEmails)
		// staffing: at least 2 responders (managers count) and at least 1 manager
		staff := (math.Min(float64(resp), 2)/2 + math.Min(float64(mgr), 1)) / 2 * 100
		var sMiss []string
		if resp < 2 {
			sMiss = append(sMiss, fmt.Sprintf("needs %d more responder(s) (has %d of 2; managers count)", 2-resp, resp))
		}
		if mgr < 1 {
			sMiss = append(sMiss, "no manager (add a user with the team role of manager)")
		}
		// escalation policies assigned to the team
		var tp []*policyData
		for _, ep := range eps {
			for _, tr := range ep.Teams {
				if tr.ID == t.ID {
					tp = append(tp, pols[ep.ID])
					break
				}
			}
		}
		passN := 0
		var eMiss []string
		assigned := map[string]bool{}
		for _, p := range tp {
			if ok, _, _, reason := redundancy(p); ok {
				passN++
			} else {
				eMiss = append(eMiss, p.ep.Name+" ("+reason+")")
			}
			for _, us := range p.users {
				for u := range us {
					if teamMember[u] {
						assigned[u] = true
					}
				}
			}
		}
		esc := 0.0
		eText := ""
		if len(tp) == 0 {
			eText = "no escalation policy is assigned to this team"
		} else {
			esc = float64(passN) / float64(len(tp)) * 100
			if len(eMiss) > 0 {
				sort.Strings(eMiss)
				if len(eMiss) > 3 {
					eMiss = append(eMiss[:3], fmt.Sprintf("and %d more", len(eMiss)-3))
				}
				eText = fmt.Sprintf("%d of %d policies fail: %s", len(tp)-passN, len(tp), strings.Join(eMiss, "; "))
			}
		}
		// notification preferences of team members on the team's policies
		notif := 0.0
		nText := ""
		if len(assigned) == 0 {
			nText = "no team member is assigned to one of the team's escalation policies"
		} else {
			var notReady []string
			for u := range assigned {
				if !eoTeams[t.ID] && len(qualifying(userByID[u])) == 0 {
					notReady = append(notReady, userByID[u].Name)
				}
			}
			notif = float64(len(assigned)-len(notReady)) / float64(len(assigned)) * 100
			if len(notReady) > 0 {
				nText = fmt.Sprintf("%d of %d assigned members lack a high-urgency SMS/phone/push rule: %s", len(notReady), len(assigned), capNames(notReady, 5))
			}
		}
		composite := (staff + esc + notif) / 3
		if staff >= 99.99 && esc >= 99.99 && notif >= 99.99 {
			continue
		}
		trows = append(trows, teamRow{composite, t.Name, []any{t.Name, t.HTMLURL, capPct(composite), capPct(staff), strings.Join(sMiss, "; "), capPct(esc), eText, capPct(notif), nText, strings.Join(mgrEmails, "; ")}})
	}
	sort.Slice(trows, func(i, j int) bool {
		if trows[i].score != trows[j].score {
			return trows[i].score < trows[j].score
		}
		return trows[i].name < trows[j].name
	})
	tt := Table{Name: "Teams not fully ready", Columns: []string{"Team", "URL", "Team readiness %", "Staffing %", "Staffing: what's missing", "Escalation policies %", "Escalation policies: what's missing", "Notifications %", "Notifications: what's missing", "Manager emails"}}
	for _, r := range trows {
		tt.Rows = append(tt.Rows, r.row)
	}
	m6 := Metric{Key: "team", Name: "Team Readiness",
		Definition: "Teams that are fully ready ÷ teams in scope. A team is ready when it has at least 2 responders (managers count) and at least 1 manager, every escalation policy assigned to the team passes the Escalation Redundancy check, and every team member on those policies has a high-urgency SMS/phone/push notification rule (an email-only team always passes this part). Team score = average of the three parts.",
		Num:        float64(len(teams) - len(trows)), Den: float64(len(teams)), Unit: "teams fully ready", Tables: []Table{tt}}

	rep := &Report{
		Serviceless: serviceless,
		Exclusions:  buildExclusions(s, allUsers, allTeams, allSvcs),
		GeneratedAt: now.Format("01-02-2006 15:04 MST"), TimeZone: s.TimeZone,
		Day: now.Format(dayLayout), SeasonStart: s.SeasonStart, TargetDate: s.TargetDate,
		Window:   fmt.Sprintf("%s → %s", fmtT(seasonStart), fmtT(targetEnd)),
		RedBelow: s.RedBelow, AmberBelow: s.AmberBelow,
		Counts: []string{
			fmt.Sprintf("%d users loaded, %d responders in scope (%d only on email-only teams, counted as notification ready)", len(allUsers), len(respIDs), emailOnlyN),
			fmt.Sprintf("%d teams in scope, %d services in scope, %d policies", len(teams), len(svcTeams), len(polOrder)),
			fmt.Sprintf("%d escalation policies on in-scope teams have no in-scope service; %d of them are included", len(serviceless), len(serviceless)-len(extraPols)),
			fmt.Sprintf("Excluded: %d users, %d teams, %d services; team include list: %d", len(exUsers), len(s.ExcludedTeams), len(exSvcs), len(s.IncludedTeams)),
		},
	}
	for _, m := range []Metric{m1, m2, m3, m4, m6} {
		num, den := m.Num, m.Den
		if m.rawDen > 0 { // hours: Num and Den are rounded, and a gap of minutes would vanish
			num, den = m.rawNum, m.rawDen
		}
		m.Pct = pct1(num, den)
		m.Status = statusOf(s, pctOf(num, den), den)
		if m.Info {
			m.Status = "info"
		}
		rep.Metrics = append(rep.Metrics, m)
	}
	logf("Done.")
	return rep, nil
}

func addUser(m map[int]map[string]bool, lvl int, id string) {
	if m[lvl] == nil {
		m[lvl] = map[string]bool{}
	}
	m[lvl][id] = true
}

// responderTeams maps every responder (non-observer, eligible member of an
// in-scope team) to the names of their teams that need an SMS, phone or push
// rule. Email-only teams are left out, so a responder only on those maps to
// an empty list: ready, and never listed as not ready.
func responderTeams(teams []Team, members [][]Member, eligible, emailOnly map[string]bool) map[string][]string {
	out := map[string][]string{}
	for i, t := range teams {
		for _, m := range members[i] {
			if m.Role == "observer" || !eligible[m.User.ID] {
				continue
			}
			if emailOnly[t.ID] {
				if _, ok := out[m.User.ID]; !ok {
					out[m.User.ID] = []string{}
				}
				continue
			}
			out[m.User.ID] = append(out[m.User.ID], t.Name)
		}
	}
	return out
}
