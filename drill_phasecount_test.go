package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func sixEPs(t *testing.T, oncall map[string][]string) *mockPD {
	var eps []string
	for i := 1; i <= 6; i++ {
		id := fmt.Sprint("E", i)
		eps = append(eps, id)
		if _, ok := oncall[id]; !ok {
			oncall[id] = []string{fmt.Sprint("U", i)}
		}
	}
	return newMock(t, oncall, eps...)
}

func phaseSizes(d *Drill) []int {
	var n []int
	for _, p := range d.Phases {
		n = append(n, len(p.EPIDs))
	}
	return n
}

func TestPhaseCountSpreadsEvenly(t *testing.T) {
	m := sixEPs(t, map[string][]string{})
	e := testEngine(t, m, t.TempDir())
	req := testRequest
	req.PhaseCount = 3
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if fmt.Sprint(phaseSizes(d)) != "[2 2 2]" || len(d.Plan.Overlaps) != 0 || d.Phases[0].PlannedStart != nil {
		t.Fatal(phaseSizes(d), d.Plan.Overlaps)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	start(t, e) // unscheduled: no start window
}

func TestPhaseSizeOnly(t *testing.T) {
	m := sixEPs(t, map[string][]string{})
	e := testEngine(t, m, t.TempDir())
	req := testRequest
	req.PhaseSize = 4
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(phaseSizes(e.active())) != "[4 2]" {
		t.Fatal(phaseSizes(e.active()))
	}
}

// Fewer phases than a conflict-free plan needs: overlaps go to the plan for a
// decision instead of refusing.
func TestPhaseCountBelowConflictsMakesOverlaps(t *testing.T) {
	m := sixEPs(t, map[string][]string{"E1": {"U1"}, "E2": {"U1"}, "E3": {"U1"}})
	e := testEngine(t, m, t.TempDir())
	req := testRequest
	req.PhaseCount = 2
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if fmt.Sprint(phaseSizes(d)) != "[3 3]" || len(d.Plan.Overlaps) != 1 {
		t.Fatal(phaseSizes(d), d.Plan.Overlaps)
	}
	if e.Approve(d.Plan.Seed, true) == nil {
		t.Fatal("approved with an undecided overlap")
	}
}

func TestPhaseCountRefusals(t *testing.T) {
	m := sixEPs(t, map[string][]string{})
	e := testEngine(t, m, t.TempDir())
	for _, c := range []struct {
		count, size int
		want        string
	}{
		{2, 2, "use at least 3 phases, or at least 3 policies per phase"},
		{7, 0, "use at most 6 phases"},
		{0, 101, "between 1 and 100"},
		{-1, 0, "between 1 and 200"},
	} {
		req := testRequest
		req.PhaseCount, req.PhaseSize = c.count, c.size
		req.DryRun = true
		if err := e.CreatePlan(context.Background(), req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestScheduledPhaseCount(t *testing.T) {
	m := sixEPs(t, map[string][]string{})
	e := testEngine(t, m, t.TempDir())
	e.now = func() time.Time { return day(1, 8, 0) }
	req := testRequest
	req.PhaseCount = 2
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-04-2027", Windows: []string{"01-04-2027 09:00-17:00"}}
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if fmt.Sprint(phaseSizes(d)) != "[3 3]" || d.Phases[0].PlannedStart == nil {
		t.Fatal(phaseSizes(d))
	}
	req.PhaseCount = 5 // the window holds 4 slots
	req.DryRun = true
	if err := e.CreatePlan(context.Background(), req); err == nil || !strings.Contains(err.Error(), "only has 4 time slots") {
		t.Fatal(err)
	}
}
