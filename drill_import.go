package main

// Importing an exported drill plan, so that the plan people were told about is
// the one that runs. Only the policies in the file are drilled: nothing added
// to PagerDuty or to Settings afterwards gets in.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

const stampLayout = "01-02-2006 15:04:05 MST" // as written by stamp

type importedRow struct {
	Phase               int // 0 when failed
	EPID                string
	Name, Team, Service string
	URL, FailReason     string
	Users               []string // names who could be paged when exported
	OverlapAccepted     bool
}

type importedPlan struct {
	DrillID, Template, RunLabel string
	TeamNames                   []string
	Schedule                    *Schedule
	PhaseSize, PhaseCount       int
	Starts                      map[int][2]time.Time // phase: planned start, latest start
	Rows                        []importedRow
}

// parseStamp reads a time written by stamp, on this computer or in the
// Settings time zone.
func parseStamp(v string, zone *time.Location) (time.Time, error) {
	for _, loc := range []*time.Location{time.Local, zone} {
		// an unknown zone name parses without error but with the wrong offset,
		// so check that it writes back the same
		if t, err := time.ParseInLocation(stampLayout, v, loc); err == nil && t.In(loc).Format(stampLayout) == v {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot read the time %q: import on a computer (or with a Settings time zone) matching the one that exported the plan", v)
}

var scheduleRe = regexp.MustCompile(`^(\S+) to (\S+), (.*) \(([^()]+)\)$`)

// parseSchedule is the reverse of Schedule.String.
func parseSchedule(v string) (*Schedule, error) {
	if v == "" || v == "No schedule" {
		return nil, nil
	}
	m := scheduleRe.FindStringSubmatch(v)
	if m == nil {
		return nil, fmt.Errorf("cannot read the schedule %q", v)
	}
	sc := &Schedule{StartDate: m[1], EndDate: m[2], TimeZone: m[4]}
	days := map[string]int{}
	for d := time.Sunday; d <= time.Saturday; d++ {
		days[d.String()[:3]] = int(d)
	}
	detail := m[3]
	switch {
	case detail == "24x7":
		sc.Mode = ScheduleAllDay
	case len(detail) >= 3 && detail[0] >= 'A' && detail[0] <= 'Z': // "Mon, Tue 09:00-17:00"
		sc.Mode = ScheduleWeekly
		for _, part := range strings.Split(detail, ", ") {
			day, rest, _ := strings.Cut(part, " ")
			if n, ok := days[day]; ok {
				sc.Days = append(sc.Days, n)
				part = rest
			}
			if part != "" {
				sc.Ranges = append(sc.Ranges, part)
			}
		}
	default:
		sc.Mode = ScheduleExact
		sc.Windows = strings.Split(detail, "; ")
	}
	return sc, nil
}

// tableRows returns the rows under the header of a sheet, by column name.
func tableRows(f *excelize.File, name string, need ...string) ([]map[string]string, error) {
	rows, err := f.GetRows(name)
	if err != nil || len(rows) == 0 {
		return nil, fmt.Errorf("the file has no %q sheet: choose a file made with Export plan", name)
	}
	col := map[string]bool{}
	for _, h := range rows[0] {
		col[h] = true
	}
	for _, n := range need {
		if !col[n] {
			return nil, fmt.Errorf("the %q sheet has no %q column: choose a file made with Export plan", name, n)
		}
	}
	var out []map[string]string
	for _, r := range rows[1:] {
		m := map[string]string{}
		for i, h := range rows[0] {
			if i < len(r) {
				m[h] = strings.TrimSpace(r[i])
			}
		}
		out = append(out, m)
	}
	return out, nil
}

var phaseStartRe = regexp.MustCompile(`^Phase (\d+) start$`)

// parsePlanXLSX reads a workbook written by PlanWorkbook.
func parsePlanXLSX(r io.Reader, zone *time.Location) (*importedPlan, error) {
	f, err := excelize.OpenReader(r, excelize.Options{UnzipSizeLimit: 200 << 20})
	if err != nil {
		return nil, fmt.Errorf("not an Excel file: %w", err)
	}
	defer f.Close()
	summary, err := tableRows(f, "Plan summary", "Item", "Value")
	if err != nil {
		return nil, err
	}
	p := &importedPlan{Starts: map[int][2]time.Time{}}
	for _, r := range summary {
		item, v := r["Item"], r["Value"]
		switch item {
		case "Drill":
			p.DrillID = v
		case "Teams":
			p.TeamNames = cleanList(strings.Split(v, "; "))
		case "Service name convention":
			p.Template = v
		case "Run label":
			p.RunLabel = v
		case "Schedule":
			if p.Schedule, err = parseSchedule(v); err != nil {
				return nil, err
			}
		case "Policies per phase (most)":
			p.PhaseSize, _ = strconv.Atoi(v)
		case "Phase count requested":
			var n int
			if _, err := fmt.Sscanf(v, "exactly %d", &n); err == nil {
				p.PhaseCount = n
			}
		}
		if m := phaseStartRe.FindStringSubmatch(item); m != nil {
			start, latest, ok := strings.Cut(strings.TrimSuffix(v, ")"), " (no later than ")
			if !ok {
				return nil, fmt.Errorf("cannot read %s: %q", item, v)
			}
			var at [2]time.Time
			for i, s := range []string{start, latest} {
				if at[i], err = parseStamp(s, zone); err != nil {
					return nil, err
				}
			}
			n, _ := strconv.Atoi(m[1])
			p.Starts[n] = at
		}
	}
	if p.Template == "" {
		return nil, errors.New("the file has no service name convention: choose a file made with Export plan")
	}

	eps, err := tableRows(f, "Escalation policies", "Phase", "Escalation policy", "Team", "Service to be created", "Users who could be paged", "Failure reason", "URL")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i, r := range eps {
		row := importedRow{Name: r["Escalation policy"], Team: r["Team"], Service: r["Service to be created"], URL: r["URL"], FailReason: r["Failure reason"]}
		if row.Name == "" && row.URL == "" {
			continue
		}
		row.EPID = row.URL[strings.LastIndexAny(row.URL, "/#")+1:]
		if row.EPID == "" || seen[row.EPID] {
			return nil, fmt.Errorf("row %d of the escalation policies has a missing or repeated URL", i+2)
		}
		seen[row.EPID] = true
		for _, n := range strings.Split(r["Users who could be paged"], "; ") {
			if n != "" {
				row.Users = append(row.Users, n)
			}
		}
		if row.FailReason == "" {
			if row.Phase, err = strconv.Atoi(r["Phase"]); err != nil || row.Phase < 1 || row.Phase > maxPhases {
				return nil, fmt.Errorf("row %d of the escalation policies has no usable phase number", i+2)
			}
			if row.Service == "" {
				return nil, fmt.Errorf("row %d of the escalation policies has no service name", i+2)
			}
		}
		p.Rows = append(p.Rows, row)
	}

	// overlaps accepted in the exported plan stay accepted
	if rows, err := f.GetRows("Overlaps"); err == nil && len(rows) > 1 {
		for _, r := range rows[1:] {
			if len(r) < 5 {
				continue
			}
			for _, line := range strings.Split(r[4], "\n") {
				for i := range p.Rows {
					if strings.HasPrefix(line, p.Rows[i].Name+" (") && strings.HasSuffix(line, ", accepted)") {
						p.Rows[i].OverlapAccepted = true
					}
				}
			}
		}
	}
	return p, nil
}

// ImportPlan makes a drill from an exported plan. It only reads from
// PagerDuty. The drill still has to be approved, and each phase started. With
// mock, nothing is saved: the plan gets invented responses and a full report.
func (e *Engine) ImportPlan(ctx context.Context, file io.Reader, fromEmail string, mock bool) (err error) {
	if !e.op.TryLock() {
		return errBusy
	}
	defer e.op.Unlock()
	var d *Drill
	action := "drill import"
	if mock {
		action = "mock drill import"
	}
	defer func() {
		if err != nil {
			e.audit(d, 0, e.actor, action, "", err, "")
		}
	}()
	if !mock && e.active() != nil {
		return errors.New("a drill is already active: end or discard it first")
	}
	fromEmail = strings.TrimSpace(fromEmail)
	if fromEmail == "" && !mock {
		return errors.New("enter the PagerDuty user email to create and resolve incidents as")
	}
	zone := time.Local
	if e.timeZone != nil {
		if z, err := time.LoadLocation(e.timeZone()); err == nil {
			zone = z
		}
	}
	p, err := parsePlanXLSX(file, zone)
	if err != nil {
		return err
	}
	c, err := e.client()
	if err != nil {
		return err
	}
	if !mock {
		if err := checkUser(ctx, c, fromEmail); err != nil {
			return err
		}
	}

	now := e.now()
	cfg := DrillConfig{NameTemplate: p.Template, RunLabel: p.RunLabel, FromEmail: fromEmail, Schedule: p.Schedule,
		PhaseSize: p.PhaseSize, PhaseCount: p.PhaseCount, ImportedFrom: p.DrillID}
	if cfg.ImportedFrom == "" {
		cfg.ImportedFrom = "an exported plan"
	}
	if e.thresholds != nil {
		cfg.RedBelow, cfg.AmberBelow = e.thresholds()
	}

	// only teams still on the drill list in Settings may be paged
	teams, err := e.Teams(ctx)
	if err != nil {
		return err
	}
	byID, byName := map[string]Team{}, map[string]Team{}
	for _, t := range teams {
		byID[t.ID], byName[t.Name] = t, t
	}
	inFile := toSet(p.TeamNames)
	all, err := fetchAll[EscalationPolicy](ctx, c, "/escalation_policies", nil, "escalation_policies")
	if err != nil {
		return err
	}
	current := map[string]EscalationPolicy{}
	for _, ep := range all {
		current[ep.ID] = ep
	}

	var changes []string
	var eps []*PlanEP
	var found []EscalationPolicy
	teamIDs := map[string]string{} // id -> name
	for _, name := range p.TeamNames {
		if t, ok := byName[name]; ok {
			teamIDs[t.ID] = t.Name
		}
	}
	for _, r := range p.Rows {
		ep := &PlanEP{EPID: r.EPID, Name: r.Name, URL: r.URL, TeamName: r.Team, TeamID: byName[r.Team].ID,
			ServiceName: r.Service, Phase: r.Phase, FailReason: r.FailReason, OverlapAccepted: r.OverlapAccepted, Members: []EPMember{}}
		eps = append(eps, ep)
		if ep.FailReason != "" {
			continue
		}
		cur, ok := current[r.EPID]
		var team Team
		var allowed bool
		if ok && len(cur.Teams) > 0 {
			team, allowed = byID[cur.Teams[0].ID]
		}
		switch {
		case !ok:
			ep.FailReason = "escalation policy no longer exists"
		case !allowed:
			ep.FailReason = "its team is not on the drill list in Settings"
		case team.Name != r.Team && !inFile[team.Name] && byName[r.Team].ID != "":
			ep.FailReason = "moved to " + team.Name + ", which was not in the imported plan"
		default:
			if team.Name != r.Team {
				changes = append(changes, fmt.Sprintf("%s: its team is now %s (%s in the file)", r.Name, team.Name, r.Team))
			}
			ep.TeamID, ep.TeamName = team.ID, team.Name
			teamIDs[team.ID] = team.Name
			found = append(found, cur)
			continue
		}
		ep.Phase = 0
		changes = append(changes, fmt.Sprintf("%s (%s) will not be drilled: %s", r.Name, r.Team, ep.FailReason))
	}
	if len(found) == 0 {
		return errors.New("none of the escalation policies in the file can be drilled: " + strings.Join(changes, "; "))
	}
	for id := range teamIDs {
		cfg.TeamIDs = append(cfg.TeamIDs, id)
	}
	sort.Slice(cfg.TeamIDs, func(i, j int) bool { return teamIDs[cfg.TeamIDs[i]] < teamIDs[cfg.TeamIDs[j]] })
	for _, id := range cfg.TeamIDs {
		cfg.TeamNames = append(cfg.TeamNames, teamIDs[id])
	}
	members, err := epMembers(ctx, c, found, now)
	if err != nil {
		return err
	}
	services, err := epServices(ctx, c)
	if err != nil {
		return err
	}

	// the phases exactly as in the file
	var phases []*Phase
	byNumber := map[int]*Phase{}
	for _, ep := range eps {
		if ep.FailReason != "" {
			continue
		}
		ph := byNumber[ep.Phase]
		if ph == nil {
			ph = &Phase{Number: ep.Phase, Status: PhasePending, Items: []*Item{}}
			if at, ok := p.Starts[ep.Phase]; ok {
				start, latest := at[0], at[1]
				ph.PlannedStart, ph.StartBy = &start, &latest
			} else if p.Schedule != nil {
				return fmt.Errorf("the file has no planned start for phase %d", ep.Phase)
			}
			byNumber[ep.Phase] = ph
			phases = append(phases, ph)
		}
		ph.EPIDs = append(ph.EPIDs, ep.EPID)
	}
	sort.Slice(phases, func(i, j int) bool { return phases[i].Number < phases[j].Number })

	// who would be paged now, and anyone who was not on the exported list
	from, to := now, now.Add(e.wait)
	for _, ph := range phases {
		if ph.StartBy != nil && ph.StartBy.Add(slotRun).After(to) {
			to = ph.StartBy.Add(slotRun)
		}
	}
	spans, err := e.onCallSpans(ctx, c, found, from, to)
	if err != nil {
		return err
	}
	listed := map[string]map[string]bool{}
	for _, r := range p.Rows {
		listed[r.EPID] = toSet(r.Users)
	}
	for _, ep := range eps {
		if ep.FailReason != "" {
			continue
		}
		ph := byNumber[ep.Phase]
		since, until := now, now.Add(e.wait)
		if ph.PlannedStart != nil && ph.StartBy.Add(slotRun).After(now) {
			since, until = *ph.PlannedStart, ph.StartBy.Add(slotRun)
		}
		ep.Users, ep.Primary = usersBetween(spans[ep.EPID], since, until)
		ep.Members = members[ep.EPID]
		ep.Services = serviceList(services, ep.EPID)
		ep.Path = pathOf(current[ep.EPID])
		var added []string
		for _, u := range ep.Users {
			if !listed[ep.EPID][u.Name] {
				added = append(added, u.Name)
			}
		}
		if len(added) > 0 {
			changes = append(changes, fmt.Sprintf("%s (phase %d) can now page people who were not listed in the file: %s", ep.Name, ep.Phase, strings.Join(added, ", ")))
		}
		if len(ep.Users) == 0 {
			ep.FailReason = reasonNoOncalls
			changes = append(changes, fmt.Sprintf("%s (%s) will not be drilled: %s", ep.Name, ep.TeamName, reasonNoOncalls))
			kept := []string{}
			for _, id := range ph.EPIDs {
				if id != ep.EPID {
					kept = append(kept, id)
				}
			}
			ph.EPIDs, ep.Phase = kept, 0
		}
	}
	if err := checkNames(ctx, c, eps); err != nil {
		return err
	}

	d = &Drill{ID: "D" + now.Format("20060102-150405") + fmt.Sprintf("-%04x", newSeed()&0xffff), CreatedAt: now, Status: StatusAwaiting, Config: cfg,
		Plan: Plan{Seed: newSeed(), CreatedAt: now, EPs: eps, Changes: changes}, Phases: phases}
	renumber(d) // drops phases left empty
	if len(d.Phases) == 0 {
		return errors.New("nobody can be paged by the policies in the file: " + strings.Join(changes, "; "))
	}
	d.Plan.Overlaps = findOverlaps(d)
	d.Report = buildReport(d, now)
	if mock {
		e.mu.Lock()
		simulate(d, now)
		e.dryRun = d
		e.mu.Unlock()
	} else if err := e.update(d, func() { e.drills = append(e.drills, d) }); err != nil {
		return err
	}
	e.audit(d, 0, e.actor, action, strings.Join(cfg.TeamNames, ", "), nil,
		fmt.Sprintf("from %s: %d escalation policies, %d phases", cfg.ImportedFrom, len(found), len(d.Phases)))
	return nil
}
