package main

// Excel exports for the drill plan, drill report and audit log.

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

type sheet struct {
	name string
	cols []string
	rows [][]any
	// optional heading block above the table
	title string
	info  [][2]any
	// status colour (a statusFill key) by {row index in rows, column index}
	fills map[[2]int]string
}

func (s *sheet) fill(row, col int, status string) {
	if s.fills == nil {
		s.fills = map[[2]int]string{}
	}
	s.fills[[2]int{row, col}] = status
}

func columnWidth(c string) float64 {
	switch {
	case strings.HasSuffix(c, "URL") || c == "Error" || c == "Detail" || c == "Explanation" || c == "Failure reasons" ||
		c == "Users notified" || c == "Acknowledgements" || strings.HasPrefix(c, "Users who") || strings.HasPrefix(c, "Service"):
		return 45
	case c == "Email" || c == "Escalation policy" || c == "Metric" || c == "Item" || c == "Target" || c == "Value":
		return 36
	}
	switch c {
	case "Scenario", "Expected result", "Failed notifications", "Failure statuses":
		return 45
	case "Target", "Expected from script", "Reported":
		return 32
	}
	return 22
}

func workbook(sheets ...sheet) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()
	head, err := headStyle(f)
	if err != nil {
		return nil, err
	}
	title, err := titleStyle(f)
	if err != nil {
		return nil, err
	}
	wrap, err := wrapStyle(f)
	if err != nil {
		return nil, err
	}
	fills, err := fillStyles(f)
	if err != nil {
		return nil, err
	}
	for i, s := range sheets {
		if i == 0 {
			if err := f.SetSheetName("Sheet1", s.name); err != nil {
				return nil, err
			}
		} else if _, err := f.NewSheet(s.name); err != nil {
			return nil, err
		}
		var werr error
		set := func(col, row int, v any) string {
			cell, _ := excelize.CoordinatesToCellName(col, row)
			if err := f.SetCellValue(s.name, cell, v); err != nil && werr == nil {
				werr = err
			}
			return cell
		}
		hr := 1 // header row
		if s.title != "" {
			set(1, 1, s.title)
			_ = f.SetCellStyle(s.name, "A1", "A1", title)
			for k, kv := range s.info {
				set(1, k+2, kv[0])
				set(2, k+2, kv[1])
			}
			hr = len(s.info) + 3
		}
		for c, name := range s.cols {
			set(c+1, hr, name)
			col, _ := excelize.ColumnNumberToName(c + 1)
			_ = f.SetColWidth(s.name, col, col, columnWidth(name))
		}
		for r, row := range s.rows {
			for c, v := range row {
				cell := set(c+1, hr+1+r, v)
				if u, ok := v.(string); ok && strings.HasPrefix(u, "https://") && !strings.ContainsAny(u, "; \n") {
					_ = f.SetCellHyperLink(s.name, cell, u, "External")
				}
			}
		}
		if werr != nil {
			return nil, werr
		}
		first, _ := excelize.CoordinatesToCellName(1, hr)
		lastHead, _ := excelize.CoordinatesToCellName(len(s.cols), hr)
		last, _ := excelize.CoordinatesToCellName(len(s.cols), hr+len(s.rows))
		_ = f.SetCellStyle(s.name, first, lastHead, head)
		if len(s.rows) > 0 {
			below, _ := excelize.CoordinatesToCellName(1, hr+1)
			_ = f.SetCellStyle(s.name, below, last, wrap)
		}
		for at, status := range s.fills {
			cell, _ := excelize.CoordinatesToCellName(at[1]+1, hr+1+at[0])
			_ = f.SetCellStyle(s.name, cell, cell, fills[status])
		}
		if s.title == "" {
			_ = f.AutoFilter(s.name, first+":"+last, nil)
			_ = f.SetPanes(s.name, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
		}
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// pctStatus colours a percentage with the readiness thresholds.
func pctStatus(r *DrillReport, v *float64) string {
	switch {
	case v == nil:
		return "na"
	case *v < r.RedBelow:
		return "red"
	case *v < r.AmberBelow:
		return "amber"
	}
	return "green"
}

func zeroIsGood(n int) string {
	if n == 0 {
		return "green"
	}
	return "red"
}

func pctText(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", *v)
}

func stamp(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Local().Format("01-02-2006 15:04:05 MST")
}

func minutes(s *float64) any {
	if s == nil {
		return "n/a"
	}
	return round1(*s / 60)
}

func orNA(v *float64) any {
	if v == nil {
		return "n/a"
	}
	return *v
}

func PlanWorkbook(d *Drill) ([]byte, error) {
	status := d.Status
	phased, failed := 0, 0
	eps := append([]*PlanEP(nil), d.Plan.EPs...)
	sort.SliceStable(eps, func(i, j int) bool {
		if eps[i].Phase != eps[j].Phase {
			return eps[i].Phase < eps[j].Phase
		}
		return eps[i].Name < eps[j].Name
	})
	var rows [][]any
	for _, e := range eps {
		names := func(us []UserRef) string {
			var n []string
			for _, u := range us {
				n = append(n, u.Name)
			}
			return strings.Join(n, "; ")
		}
		var planned string
		for _, p := range d.Phases {
			if e.FailReason == "" && p.Number == e.Phase {
				planned = stamp(p.PlannedStart)
			}
		}
		var phase any = e.Phase
		svc := e.ServiceName
		if e.FailReason != "" {
			phase, svc = "failed", ""
			failed++
		} else {
			phased++
		}
		rows = append(rows, []any{phase, planned, e.Name, e.TeamName, svc, names(e.Primary), names(e.Users), e.FailReason, e.URL})
	}
	summary := [][]any{
		{"Drill", d.ID}, {"Status", status}, {"Teams", strings.Join(d.Config.TeamNames, "; ")},
		{"Service name convention", d.Config.NameTemplate}, {"Run label", d.Config.RunLabel},
		{"Schedule", d.Config.Schedule.String()}, {"Responders reached", d.Plan.Coverage},
		{"Overlaps", overlapSummary(d.Plan.Overlaps)},
		{"Imported from", d.Config.ImportedFrom},
		{"Phase count requested", phaseCountText(d.Config.PhaseCount)}, {"Policies per phase (most)", d.Config.size(phaseSize)},
		{"Phases", len(d.Phases)}, {"Escalation policies in phases", phased}, {"Failed escalation policies", failed},
		{"Seed", strconv.FormatUint(d.Plan.Seed, 10)}, {"Generated", stamp(&d.Plan.CreatedAt)}, {"Approved", stamp(d.Plan.ApprovedAt)},
	}
	for _, p := range d.Phases {
		summary = append(summary, []any{fmt.Sprintf("Phase %d EPs", p.Number), len(p.EPIDs)})
		if p.PlannedStart != nil {
			summary = append(summary, []any{fmt.Sprintf("Phase %d start", p.Number), stamp(p.PlannedStart) + " (no later than " + stamp(p.StartBy) + ")"})
		}
	}
	var notes [][]any
	for _, n := range d.Plan.Notes {
		notes = append(notes, []any{n})
	}
	for _, n := range d.Plan.Changes {
		summary = append(summary, []any{"Changed since the imported file", n})
	}
	var overlaps [][]any
	ov := sheet{name: "Overlaps", cols: []string{"Phase", "Planned start", "Person", "Kind", "Policies (level)", "Teams", "Decision"}}
	for i, o := range d.Plan.Overlaps {
		var pols, teams []string
		for _, oe := range o.EPs {
			lvl := "higher level"
			if oe.Level1 {
				lvl = "level 1"
			}
			state := "needs a decision"
			if oe.Accepted {
				state = "accepted"
			}
			pols = append(pols, fmt.Sprintf("%s (%s, %s)", oe.Name, lvl, state))
			teams = append(teams, oe.TeamName)
		}
		decision, fill := "Needs a decision", "red"
		if o.Accepted {
			decision, fill = "Accepted", "amber"
		}
		overlaps = append(overlaps, []any{o.Phase, stamp(o.PlannedStart), o.User.Name, o.Kind, strings.Join(pols, "\n"), strings.Join(cleanList(teams), "; "), decision})
		ov.fill(i, 6, fill)
	}
	ov.rows = overlaps
	return workbook(
		sheet{name: "Plan summary", cols: []string{"Item", "Value"}, rows: summary},
		ov,
		epUsersSheet(d),
		sheet{name: "Escalation policies", cols: []string{"Phase", "Planned start", "Escalation policy", "Team", "Service to be created", "Users who are level 1", "Users who could be paged", "Failure reason", "URL"}, rows: rows},
		sheet{name: "Short phases", cols: []string{"Explanation"}, rows: notes},
	)
}

const simulatedNote = "SIMULATED: mock drill with invented responses. Nobody was paged and nothing was created in PagerDuty."

func resultText(status string) string {
	switch status {
	case "green":
		return "Met"
	case "red":
		return "Missed"
	case "amber":
		return "Review"
	case "na":
		return "n/a"
	}
	return ""
}

func metricSheet(name string, rows []MetricRow) sheet {
	s := sheet{name: name, cols: []string{"Metric", "Value", "Target", "Result", "Detail"}}
	for i, m := range rows {
		s.rows = append(s.rows, []any{m.Name, m.Value, m.Target, resultText(m.Status), m.Detail})
		if m.Status != "" {
			s.fill(i, 1, m.Status)
			s.fill(i, 3, m.Status)
		}
	}
	return s
}

func ReportWorkbook(d *Drill) ([]byte, error) {
	r := d.Report
	if r == nil {
		return nil, fmt.Errorf("no report has been saved yet")
	}
	o := r.Overall
	sim := d.Simulation

	overall := metricSheet("Success metrics", r.Success)
	overall.title = "PagerDuty Responder Drill Report"
	status := d.ID + " (" + d.Status + ")"
	overall.info = [][2]any{{"Generated", stamp(&r.GeneratedAt)}, {"Drill", status}, {"Teams", strings.Join(d.Config.TeamNames, "; ")}}
	if sim != nil {
		overall.title += " - SIMULATED"
		overall.info = append([][2]any{{"Note", simulatedNote}}, overall.info...)
	}
	diag := metricSheet("Diagnostic metrics", r.Diagnostics)

	channels := sheet{name: "Notification channels", cols: []string{"Channel", "Sent", "Failed", "Failure statuses", "Responders reached", "First acknowledgements"}}
	for i, c := range r.Channels {
		channels.rows = append(channels.rows, []any{c.Channel, c.Sent, c.Failed, c.Failures, c.Reached, c.Acks})
		if c.Failed > 0 {
			channels.fill(i, 2, "red")
		}
	}

	teams := sheet{name: "Team summary", cols: []string{"Team", "Team ID", "Service IDs", "In scope", "Tested", "Coverage %", "Reviewed", "% acknowledged", "MTTA (minutes)", "% within 5 minutes", "% unanswered", "Still escalating", "Level 1", "Level 2", "Level 3", "Level 4+", "Escalation effectiveness %", "Responders notified", "Responders who acknowledged", "Failed EPs", "Failure reasons"}}
	for i, t := range r.Teams {
		teams.rows = append(teams.rows, []any{t.Team, teamID(d, t.Team), teamServiceIDs(d, t.Team), t.InScope, t.Tested, orNA(t.Coverage), t.Reviewed, orNA(t.PctAcknowledged), minutes(t.MTTASeconds), orNA(t.PctTimely), orNA(t.PctUnanswered), t.Unfinished,
			t.Levels[0], t.Levels[1], t.Levels[2], t.Levels[3], orNA(t.PctEffective), t.Responders, t.Ackers, t.FailedEPs, strings.Join(t.FailureReasons, "\n")})
		for col, key := range map[int]string{5: "coverage", 7: "acked", 8: "mtta", 9: "timely", 10: "unanswered", 16: "effective"} {
			teams.fill(i, col, t.Status[key])
		}
		teams.fill(i, 19, zeroIsGood(t.FailedEPs))
	}

	activity := sheet{name: "Activity", cols: []string{"Item", "Value"}, rows: [][]any{
		{"Phases run", r.PhasesRun}, {"EPs run", r.EPsRun}, {"Incidents created", o.Incidents}, {"Failed EPs", o.FailedEPs},
		{"Total responders notified", o.Responders}, {"Unique responders who acknowledged", o.Ackers}, {"Total notifications", r.Notifications},
		{"Incidents resolved by responders", o.Resolved}, {"Of those, resolved without acknowledging", o.ResolvedUnacked}, {"Cleanup failures", r.CleanupFailures}}}

	phases := sheet{name: "Phases", cols: []string{"Phase", "Status", "EPs", "Incidents", "Started", "Review due", "Ended"}}
	for i, p := range r.Phases {
		phases.rows = append(phases.rows, []any{p.Number, p.Status, p.EPs, p.Incidents, stamp(p.StartedAt), stamp(p.ReviewDue), stamp(p.EndedAt)})
		switch p.Status {
		case PhaseDone:
			phases.fill(i, 1, "green")
		case PhaseCancelled, PhasePending:
			phases.fill(i, 1, "na")
		default:
			phases.fill(i, 1, "info")
		}
	}
	failures := sheet{name: "Failures", cols: []string{"Kind", "Phase", "Team", "Escalation policy", "Service ID", "Service name", "Error"}}
	for i, f := range r.Failures {
		var phase any = f.Phase
		if f.Phase == 0 {
			phase = "plan"
		}
		failures.rows = append(failures.rows, []any{f.Kind, phase, f.Team, f.EP, f.ServiceID, f.ServiceName, f.Error})
		failures.fill(i, 0, "red")
	}
	notify := sheet{name: "Notification failures", cols: []string{"Phase", "Team", "Escalation policy", "Incident ID", "Incident URL", "User", "User email", "Contact method", "Error message", "Time"}}
	for i, n := range r.NotifyFailures {
		notify.rows = append(notify.rows, []any{n.Phase, n.Team, n.EP, n.IncidentID, n.IncidentURL, n.User, n.UserEmail, n.Method, n.Error, stamp(n.At)})
		notify.fill(i, 8, "red")
	}
	incidents := sheet{name: "Incidents", cols: []string{"Phase", "Team", "Escalation policy", "Service", "Incident ID", "Incident URL", "Created", "Outcome", "Time to acknowledge (minutes)", "Within 5 minutes", "Level at acknowledgement", "Method", "Failed notifications", "Status at gather", "Users notified", "Notifications", "Acknowledgements", "Escalations", "Resolved by"}}
	for i, in := range r.Incidents {
		var level any = ""
		within := ""
		if in.Level > 0 {
			level = in.Level
		}
		if in.MTTASeconds != nil {
			within = "No"
			if *in.MTTASeconds <= timelyWindow.Seconds() {
				within = "Yes"
			}
		}
		incidents.rows = append(incidents.rows, []any{in.Phase, in.Team, in.EP, in.Service, in.IncidentID, in.URL, stamp(in.CreatedAt), in.Outcome, minutes(in.MTTASeconds), within, level, in.Method,
			strings.Join(in.Failed, "\n"), in.Status, strings.Join(in.Notified, "\n"), in.Notices, strings.Join(in.Acks, "\n"), in.Escalations, in.ResolvedBy})
		switch {
		case within == "Yes":
			incidents.fill(i, 7, "green")
		case in.Outcome == "unanswered":
			incidents.fill(i, 7, "red")
		case in.Outcome != "":
			incidents.fill(i, 7, "amber")
		}
	}

	// built afresh: a saved report does not hold what each user did
	users := usersSheet(d, buildReport(d, r.GeneratedAt).Incidents)
	sheets := []sheet{overall, diag, teams, users, channels, incidents, notify, failures, phases, activity}
	if sim == nil {
		return workbook(append(sheets, epUsersSheet(d))...)
	}
	// no real names in a simulated report; the script and checks instead
	checks := sheet{name: "Simulation check", cols: []string{"Metric", "Expected from script", "Reported", "Match"}}
	for i, c := range sim.Checks {
		match, fill := "Yes", "green"
		if !c.Match {
			match, fill = "NO", "red"
		}
		checks.rows = append(checks.rows, []any{c.Metric, c.Expected, c.Reported, match})
		checks.fill(i, 3, fill)
	}
	script := sheet{name: "Simulation script", cols: []string{"Team", "Escalation policy", "Scenario", "Expected result"}}
	for _, x := range sim.Script {
		script.rows = append(script.rows, []any{x.Team, x.EP, x.Scenario, x.Expected})
	}
	return workbook(append(sheets, checks, script)...)
}

func AuditWorkbook(entries []AuditEntry) ([]byte, error) {
	var rows [][]any
	for _, a := range entries {
		var phase any = ""
		if a.Phase > 0 {
			phase = a.Phase
		}
		rows = append(rows, []any{stamp(&a.Time), a.Actor, a.Action, a.Drill, phase, a.Target, a.Result, a.Detail})
	}
	return workbook(sheet{name: "Audit log", cols: []string{"Time", "Actor", "Action", "Drill", "Phase", "Target", "Result", "Detail"}, rows: rows})
}

func phaseCountText(n int) string {
	if n == 0 {
		return "as few as possible"
	}
	return fmt.Sprintf("exactly %d, spread evenly", n)
}
