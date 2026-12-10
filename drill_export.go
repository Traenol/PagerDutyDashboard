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

func statsRow(s Stats) []any {
	return []any{s.Team, s.Incidents, s.Reviewed, minutes(s.MTTASeconds), s.Responders, s.Ackers, orNA(s.PctAcknowledged), orNA(s.PctResolved), s.FailedEPs, strings.Join(s.FailureReasons, "\n")}
}

func ReportWorkbook(d *Drill) ([]byte, error) {
	r := d.Report
	if r == nil {
		return nil, fmt.Errorf("no report has been saved yet")
	}
	o := r.Overall

	overall := sheet{name: "Overall summary", title: "PagerDuty Responder Drill Report", cols: []string{"Metric", "Value", "Status", "Detail"},
		info: [][2]any{
			{"Generated", stamp(&r.GeneratedAt)}, {"Drill", d.ID + " (" + d.Status + ")"}, {"Teams", strings.Join(d.Config.TeamNames, "; ")},
			{"Thresholds", fmt.Sprintf("Red < %.0f%%, Amber < %.0f%%, Green ≥ %.0f%%", r.RedBelow, r.AmberBelow, r.AmberBelow)},
		}}
	add := func(metric string, value any, status, detail string) {
		overall.rows = append(overall.rows, []any{metric, value, status, detail})
		if status != "" {
			overall.fill(len(overall.rows)-1, 1, status)
			overall.fill(len(overall.rows)-1, 2, status)
		}
	}
	add("% incidents acknowledged", pctText(o.PctAcknowledged), pctStatus(r, o.PctAcknowledged), fmt.Sprintf("%d of %d reviewed incidents", o.Acknowledged, o.Reviewed))
	add("% incidents resolved by responders", pctText(o.PctResolved), pctStatus(r, o.PctResolved), fmt.Sprintf("%d of %d reviewed incidents", o.Resolved, o.Reviewed))
	add("MTTA (minutes)", minutes(o.MTTASeconds), "", "acknowledged incidents only")
	add("Total responders notified", o.Responders, "", "")
	add("Unique responders who acknowledged", o.Ackers, "", "")
	add("Phases run", r.PhasesRun, "", "")
	add("EPs run", r.EPsRun, "", "")
	add("EPs failed", o.FailedEPs, zeroIsGood(o.FailedEPs), "see the Failures sheet")
	add("Incidents created", o.Incidents, "", "")
	add("Total notifications", r.Notifications, "", "")
	for _, t := range notifyTypes {
		add("Notifications: "+t, r.ByType[t], "", "")
	}
	add("Cleanup failures", r.CleanupFailures, zeroIsGood(r.CleanupFailures), "services that could not be removed")

	teams := sheet{name: "Team summary", cols: []string{"Team", "Incidents", "Reviewed", "MTTA (minutes)", "Responders notified", "Responders who acknowledged", "% acknowledged", "% resolved by responders", "Failed EPs", "Failure reasons"}}
	for i, s := range r.Teams {
		teams.rows = append(teams.rows, statsRow(s))
		teams.fill(i, 6, pctStatus(r, s.PctAcknowledged))
		teams.fill(i, 7, pctStatus(r, s.PctResolved))
		teams.fill(i, 8, zeroIsGood(s.FailedEPs))
	}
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
	incidents := sheet{name: "Incidents", cols: []string{"Phase", "Team", "Escalation policy", "Service", "Incident ID", "Incident URL", "Created", "Status at gather", "Time to acknowledge (minutes)", "Users notified", "Notifications", "Acknowledgements", "Escalations", "Resolved by"}}
	for i, in := range r.Incidents {
		incidents.rows = append(incidents.rows, []any{in.Phase, in.Team, in.EP, in.Service, in.IncidentID, in.URL, stamp(in.CreatedAt), in.Status, minutes(in.MTTASeconds),
			strings.Join(in.Notified, "\n"), in.Notices, strings.Join(in.Acks, "\n"), in.Escalations, in.ResolvedBy})
		switch in.Status {
		case "resolved":
			incidents.fill(i, 7, "green")
		case "acknowledged":
			incidents.fill(i, 7, "amber")
		case "triggered":
			incidents.fill(i, 7, "red")
		default:
			incidents.fill(i, 7, "na")
		}
	}
	return workbook(overall, teams, phases, failures, incidents, epUsersSheet(d))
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
