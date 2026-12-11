package main

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A plan from a dry run is imported after more was added in PagerDuty: only the
// policies in the file are drilled, in the same phases.
func TestImportPlanRunsOnlyWhatWasExported(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	ctx := context.Background()
	req := testRequest
	req.DryRun = true
	if err := e.CreatePlan(ctx, req); err != nil {
		t.Fatal(err)
	}
	file, err := e.export("", true, PlanWorkbook)
	if err != nil {
		t.Fatal(err)
	}
	was := e.dryRun

	m.mu.Lock()
	m.eps = append(m.eps, "E3") // a new policy, and a new person on an old one
	m.oncall["E3"] = []string{"U3"}
	m.oncall["E1"] = []string{"U1", "U9"}
	m.mu.Unlock()

	if err := e.ImportPlan(ctx, bytes.NewReader(file), "", false); err == nil {
		t.Fatal("imported without an email")
	}
	if err := e.ImportPlan(ctx, strings.NewReader("junk"), "drill@example.com", false); err == nil {
		t.Fatal("imported junk")
	}
	if err := e.ImportPlan(ctx, bytes.NewReader(file), "drill@example.com", false); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if d.Status != StatusAwaiting || d.Config.ImportedFrom != was.ID || m.count("POST /") != 0 {
		t.Fatal(d.Status, d.Config.ImportedFrom, m.count("POST /"))
	}
	if len(d.Plan.EPs) != 2 || d.planEP("E3") != nil || len(d.Phases) != len(was.Phases) || !reflect.DeepEqual(d.Phases[0].EPIDs, was.Phases[0].EPIDs) {
		t.Fatalf("plan %+v phases %+v", d.Plan.EPs, d.Phases)
	}
	if d.planEP("E1").ServiceName != was.planEP("E1").ServiceName {
		t.Fatal("service name changed")
	}
	if len(d.Plan.Changes) != 1 || !strings.Contains(d.Plan.Changes[0], "User U9") {
		t.Fatal(d.Plan.Changes)
	}
	if err := e.Regenerate(ctx); err == nil {
		t.Fatal("regenerated an imported plan")
	}
	if err := e.Replan(ctx); err != nil {
		t.Fatal(err)
	}
	if d = e.active(); len(d.Plan.EPs) != 2 || d.planEP("E3") != nil {
		t.Fatalf("re-plan added policies: %+v", d.Plan.EPs)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	until(t, e, "phase done", func() bool { return d.Phases[0].Status == PhaseDone })
	idle(e)
	if got := m.count("POST /incidents"); got != 2 {
		t.Fatal("incidents:", got)
	}
}

// An imported plan can be run as a mock drill, even without an email.
func TestMockDrillFromImportedPlan(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	ctx := context.Background()
	req := testRequest
	req.DryRun = true
	if err := e.CreatePlan(ctx, req); err != nil {
		t.Fatal(err)
	}
	file, err := e.export("", true, PlanWorkbook)
	if err != nil {
		t.Fatal(err)
	}
	was := e.dryRun
	m.mu.Lock()
	m.eps = append(m.eps, "E3")
	m.mu.Unlock()
	if err := e.ImportPlan(ctx, bytes.NewReader(file), "", true); err != nil {
		t.Fatal(err)
	}
	d := e.dryRun
	if e.active() != nil || m.writes() != 0 || d.Simulation == nil || d.Config.ImportedFrom != was.ID {
		t.Fatal(e.active(), m.writes(), d.Config.ImportedFrom)
	}
	if d.planEP("E3") != nil || d.Report.Overall.InScope != 2 || d.Report.Overall.Tested != 2 {
		t.Fatalf("%+v", d.Report.Overall)
	}
	for _, c := range d.Simulation.Checks {
		if !c.Match {
			t.Fatalf("%+v", c)
		}
	}
	if _, err := e.export("", true, ReportWorkbook); err != nil {
		t.Fatal(err)
	}
}

func TestImportKeepsScheduleAndDropsDeletedPolicies(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	ctx := context.Background()
	req := testRequest
	req.DryRun = true
	day := time.Now().AddDate(0, 0, 7).Format("01-02-2006")
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: day, EndDate: day, Windows: []string{day + " 09:00-17:00"}}
	if err := e.CreatePlan(ctx, req); err != nil {
		t.Fatal(err)
	}
	file, err := e.export("", true, PlanWorkbook)
	if err != nil {
		t.Fatal(err)
	}
	was := e.dryRun
	m.mu.Lock()
	m.eps = []string{"E1"} // E2 was deleted since
	m.mu.Unlock()
	if err := e.ImportPlan(ctx, bytes.NewReader(file), "drill@example.com", false); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if !d.Phases[0].PlannedStart.Equal(*was.Phases[0].PlannedStart) || !d.Phases[0].StartBy.Equal(*was.Phases[0].StartBy) {
		t.Fatal(d.Phases[0].PlannedStart, was.Phases[0].PlannedStart)
	}
	if !reflect.DeepEqual(d.Config.Schedule, was.Config.Schedule) {
		t.Fatalf("%+v != %+v", d.Config.Schedule, was.Config.Schedule)
	}
	if d.planEP("E2").FailReason == "" || len(d.Phases) != 1 || len(d.Phases[0].EPIDs) != 1 {
		t.Fatalf("%+v %+v", d.planEP("E2"), d.Phases)
	}
}

func TestParseScheduleReversesString(t *testing.T) {
	for _, sc := range []*Schedule{
		{Mode: ScheduleAllDay, StartDate: "12-14-2026", EndDate: "12-18-2026", TimeZone: "America/New_York"},
		{Mode: ScheduleWeekly, StartDate: "12-14-2026", EndDate: "12-18-2026", TimeZone: "UTC", Days: []int{1, 3}, Ranges: []string{"09:00-12:00", "13:00-17:00"}},
		{Mode: ScheduleExact, StartDate: "12-14-2026", EndDate: "12-18-2026", TimeZone: "UTC", Windows: []string{"12-14-2026 09:00-17:00", "12-16-2026 22:00-02:00"}},
	} {
		got, err := parseSchedule(sc.String())
		if err != nil || !reflect.DeepEqual(got, sc) {
			t.Fatalf("%q: %+v %v", sc.String(), got, err)
		}
	}
}
