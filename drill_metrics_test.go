package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

// Worked by hand: one incident per case.
func TestDrillSuccessAndDiagnosticMetrics(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	user := func(id string) Ref { return Ref{ID: id, Type: "user_reference", Summary: id} }
	entry := func(typ string, min int, fields map[string]any) json.RawMessage {
		fields["type"], fields["created_at"] = typ, t0.Add(time.Duration(min)*time.Minute)
		b, _ := json.Marshal(fields)
		return b
	}
	page := func(id string, min int, kind, status string) json.RawMessage {
		return entry("notify_log_entry", min, map[string]any{"user": user(id), "channel": map[string]any{"type": "auto", "notification": map[string]any{"type": kind, "status": status}}})
	}
	ack := func(id string, min int, channel string) json.RawMessage {
		return entry("acknowledge_log_entry", min, map[string]any{"agent": user(id), "channel": map[string]any{"type": channel}})
	}
	up := func(min int) json.RawMessage { return entry("escalate_log_entry", min, map[string]any{}) }

	d := &Drill{Config: DrillConfig{TeamIDs: []string{"T"}, TeamNames: []string{"T"}}}
	ph := &Phase{Number: 1, Status: PhaseDone, StartedAt: &t0}
	add := func(id string, delays []int, logs ...json.RawMessage) {
		d.Plan.EPs = append(d.Plan.EPs, &PlanEP{EPID: id, Name: id, TeamID: "T", TeamName: "T", Path: &EPPath{Delays: delays}})
		inc, _ := json.Marshal(Incident{ID: id, CreatedAt: t0})
		ph.Items = append(ph.Items, &Item{EPID: id, EPName: id, TeamID: "T", TeamName: "T", IncidentID: id,
			Gathered: &Gathered{At: t0.Add(90 * time.Minute), Incident: inc, LogEntries: logs}})
		ph.EPIDs = append(ph.EPIDs, id)
	}
	// exactly 5 minutes is in time, by SMS at level 1
	add("onTime", []int{30, 30}, page("a", 0, "sms", "success"), ack("a", 5, "sms"))
	// level 2, a different person, by phone; the push to them failed
	add("escalated", []int{10, 10}, page("a", 0, "ios_push_notification", "success"), up(10),
		page("b", 10, "android_push_notification", "address_not_allowed"), page("b", 11, "phone", "success"), ack("b", 12, "phone"))
	// every level tried, nobody answered
	add("unanswered", []int{15, 15}, page("a", 0, "phone", "success"), up(15), page("a", 15, "phone", "success"))
	// path longer than the review window
	add("slow", []int{60, 60}, page("a", 0, "sms", "success"), up(60), page("c", 60, "sms", "success"))
	d.Plan.EPs = append(d.Plan.EPs, &PlanEP{EPID: "dead", Name: "dead", TeamID: "T", TeamName: "T", FailReason: reasonNoOncalls})
	d.Phases = []*Phase{ph}

	r := buildReport(d, t0)
	o := r.Overall
	got := fmt.Sprint(o.InScope, o.Tested, *o.Coverage, o.Reviewed, o.Acknowledged, *o.PctAcknowledged, *o.MTTASeconds, o.Timely, *o.PctTimely,
		o.PathKnown, o.Unanswered, o.Unfinished, *o.PctUnanswered, o.Levels, o.Methods, o.Escalated, o.Alternate, *o.PctEffective)
	// escalated before an acknowledgement: escalated (new person), unanswered (same
	// person again) and slow (new person)
	want := fmt.Sprint(5, 4, 80.0, 4, 2, 50.0, 510.0, 1, 25.0, 4, 1, 1, 25.0, [4]int{1, 1, 0, 0}, map[string]int{"phone": 1, "sms": 1}, 3, 2, 66.7)
	if got != want {
		t.Fatalf("\ngot  %s\nwant %s", got, want)
	}
	for _, m := range r.Success { // every target is missed here
		if m.Status != "red" {
			t.Fatalf("%s: %+v", m.Name, m)
		}
	}
	for _, c := range r.Channels {
		if c.Channel == "push" && (c.Sent != 2 || c.Failed != 1 || c.Failures != "address_not_allowed 1" || c.Reached != 1) {
			t.Fatalf("push: %+v", c)
		}
	}
	outcomes := []string{}
	for _, i := range r.Incidents {
		outcomes = append(outcomes, i.Outcome)
	}
	if strings.Join(outcomes, "|") != "acknowledged|acknowledged|unanswered|still escalating at review" {
		t.Fatal(outcomes)
	}
}

// The simulation's own expectations agree with the report across many shapes of
// escalation policy.
func TestSimulationChecksMatch(t *testing.T) {
	paths := []*EPPath{{Delays: []int{30}}, {Delays: []int{5, 5, 5}}, {Delays: []int{15, 15}, Loops: 2}, {Delays: []int{60, 60}}, {Delays: []int{1, 30}}, nil}
	for _, size := range []int{1, 2, 7, 20, 53} {
		d := &Drill{ID: "D1", Config: DrillConfig{TeamIDs: []string{"T"}, TeamNames: []string{"T"}}}
		ph := &Phase{Number: 1, Status: PhasePending}
		for i := 0; i < size; i++ {
			id := fmt.Sprint("E", i)
			d.Plan.EPs = append(d.Plan.EPs, &PlanEP{EPID: id, Name: id, TeamID: "T", TeamName: "T", Path: paths[(i+size)%len(paths)]})
			ph.EPIDs = append(ph.EPIDs, id)
		}
		d.Phases = []*Phase{ph}
		simulate(d, time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC))
		for _, c := range d.Simulation.Checks {
			if !c.Match {
				t.Errorf("size %d: %s: expected %s, reported %s", size, c.Metric, c.Expected, c.Reported)
			}
		}
	}
}

func TestMockDrillWritesNothingAndExports(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	req := testRequest
	req.Simulate, req.FromEmail = true, "" // no email and no dry-run tick needed
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	d := e.dryRun
	if m.writes() != 0 || e.active() != nil || d.Simulation == nil || d.Report.Overall.Tested != 2 {
		t.Fatalf("%d %+v", m.writes(), d.Report.Overall)
	}
	b, err := e.export("", true, ReportWorkbook)
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	sheets := strings.Join(f.GetSheetList(), "|")
	if sheets != "Success metrics|Diagnostic metrics|Team summary|Users|Notification channels|Incidents|Notification failures|Failures|Phases|Activity|Simulation check|Simulation script" {
		t.Fatal(sheets)
	}
	if v, _ := f.GetCellValue("Success metrics", "A1"); !strings.Contains(v, "SIMULATED") {
		t.Fatal(v)
	}
}

// A drill saved before the new metrics is recomputed on load, and Rebuild
// report fills in the escalation rules it was planned without.
func TestRebuildFillsMissingEscalationRules(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	d := approved(t, e)
	start(t, e)
	until(t, e, "phase done", func() bool { return d.Phases[0].Status == PhaseDone })
	idle(e)
	if err := e.update(d, func() {
		for _, ep := range d.Plan.EPs {
			ep.Path = nil
		}
		d.Report = &DrillReport{GeneratedAt: time.Now()} // as an older version might
	}); err != nil {
		t.Fatal(err)
	}
	e2 := testEngine(t, m, dir)
	old := e2.findLocked(d.ID)
	if len(old.Report.Success) != 5 || old.Report.Overall.PathKnown != 0 || old.Report.Overall.PctUnanswered != nil {
		t.Fatalf("on load: %+v", old.Report.Overall)
	}
	if err := e2.Rebuild(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	for _, ep := range old.Plan.EPs {
		if ep.Path == nil {
			t.Fatal("rules not filled for", ep.Name)
		}
	}
}

func TestNotificationFailuresListed(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	notify := func(user, kind, addr, status string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"type": "notify_log_entry", "created_at": t0,
			"user":    map[string]any{"id": user, "type": "user_reference", "summary": "Name " + user},
			"channel": map[string]any{"type": "auto", "notification": map[string]any{"type": kind, "address": addr, "status": status}}})
		return b
	}
	inc, _ := json.Marshal(Incident{ID: "i1", Status: "triggered", CreatedAt: t0, HTMLURL: "https://x/i1"})
	logs := []json.RawMessage{notify("u1", "sms_notification", "+15550100", "address_not_allowed"), notify("u1", "phone_notification", "+15550100", "success"), notify("u2", "push_notification", "", "error")}
	d := &Drill{Config: DrillConfig{TeamIDs: []string{"A"}, TeamNames: []string{"A"}},
		Phases: []*Phase{{Number: 2, StartedAt: &t0, Items: []*Item{{TeamID: "A", TeamName: "A", EPName: "Ep", IncidentID: "i1",
			Gathered: &Gathered{Incident: inc, LogEntries: logs, Users: map[string]string{"u1": "u1@example.com"}}}}}}}
	r := buildReport(d, t0)
	if len(r.NotifyFailures) != 2 {
		t.Fatalf("%+v", r.NotifyFailures)
	}
	a, b := r.NotifyFailures[0], r.NotifyFailures[1]
	if a.Phase != 2 || a.EP != "Ep" || a.IncidentID != "i1" || a.User != "Name u1" || a.UserEmail != "u1@example.com" || a.Method != "sms (+15550100)" || a.Error != "address_not_allowed" {
		t.Fatalf("%+v", a)
	}
	if b.UserEmail != "" || b.Method != "push" || b.Error != "error" {
		t.Fatalf("%+v", b)
	}
	if got := failedNotifyUsers(logs); !reflect.DeepEqual(got, []string{"u1", "u2"}) {
		t.Fatal(got)
	}
}
