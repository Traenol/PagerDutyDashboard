package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestUserCostTiers(t *testing.T) {
	for _, c := range []struct {
		p, h int
		want overlapCost
	}{
		{1, 0, overlapCost{}}, {0, 1, overlapCost{}},
		{2, 0, overlapCost{l1: 1}}, {1, 1, overlapCost{mixed: 1}}, {0, 3, overlapCost{higher: 2}}, {2, 1, overlapCost{l1: 1, mixed: 1}},
	} {
		if got := userCost(c.p, c.h); got != c.want {
			t.Errorf("userCost(%d,%d) = %+v", c.p, c.h, got)
		}
	}
}

// With two slots and three policies sharing Ann, one overlap is unavoidable. It
// must be Ann at level 1 on one policy and a higher level on the other, never
// level 1 on both.
func TestOverlapOnlyWhenNeededAndAtHigherLevels(t *testing.T) {
	slots := []slot{{day(4, 9, 0), day(4, 9, 30)}, {day(4, 11, 0), day(4, 11, 30)}}
	ann, cat := UserRef{"1", "Ann"}, UserRef{"3", "Cat"}
	spans := map[string][]onCallSpan{
		"A": {{user: ann, level: 1}},
		"B": {{user: ann, level: 1}},
		"C": {{user: ann, level: 2}, {user: cat, level: 1}},
	}
	for seed := uint64(0); seed < 10; seed++ {
		eps := []*PlanEP{{EPID: "A", Name: "A", TeamName: "T"}, {EPID: "B", Name: "B", TeamName: "T"}, {EPID: "C", Name: "C", TeamName: "T"}}
		plan := Plan{Seed: seed, EPs: eps}
		phases, err := schedulePhases(&plan, eps, nil, slots, spans, 1, 20, 0)
		if err != nil {
			t.Fatal(err)
		}
		d := &Drill{Plan: plan, Phases: phases}
		os := findOverlaps(d)
		if len(os) != 1 || os[0].Kind != overlapMixed || os[0].User.ID != "1" || os[0].Accepted {
			t.Fatalf("seed %d: %+v", seed, os)
		}
	}
	// with a third slot nobody overlaps
	slots = append(slots, slot{day(4, 13, 0), day(4, 13, 30)})
	eps := []*PlanEP{{EPID: "A", Name: "A"}, {EPID: "B", Name: "B"}, {EPID: "C", Name: "C"}}
	plan := Plan{Seed: 1, EPs: eps}
	phases, err := schedulePhases(&plan, eps, nil, slots, spans, 1, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if os := findOverlaps(&Drill{Plan: plan, Phases: phases}); len(os) != 0 {
		t.Fatalf("avoidable overlap: %+v", os)
	}
}

func overlapDrill(t *testing.T) (*mockPD, *Engine, *Drill, *time.Time) {
	t.Helper()
	m := newMock(t, map[string][]string{"E1": {"U1"}, "E2": {"U1"}, "E3": {"U2"}}, "E1", "E2", "E3")
	e := testEngine(t, m, t.TempDir())
	now := day(1, 8, 0)
	e.now = func() time.Time { return now }
	req := testRequest
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-04-2027", Windows: []string{"01-04-2027 09:00-11:00"}}
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	return m, e, e.active(), &now
}

func TestOverlapsMustBeAcceptedBeforeApproval(t *testing.T) {
	m, e, d, now := overlapDrill(t)
	if len(d.Phases) != 1 || len(d.Plan.Overlaps) != 1 || d.Plan.Overlaps[0].Kind != overlapL1 {
		t.Fatalf("phases %d overlaps %+v", len(d.Phases), d.Plan.Overlaps)
	}
	if err := e.Approve(d.Plan.Seed, true); err == nil || !strings.Contains(err.Error(), "need a decision") {
		t.Fatal("approved with an undecided overlap:", err)
	}
	if e.SetOverlap("accept", []string{"E3"}) == nil {
		t.Fatal("accepted a policy that is not in an overlap")
	}
	if err := e.SetOverlap("accept", []string{"E1"}); err != nil {
		t.Fatal(err)
	}
	if e.Approve(d.Plan.Seed, true) == nil {
		t.Fatal("approved with one policy of the overlap undecided")
	}
	if err := e.SetOverlap("accept", []string{"E2"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	if e.SetOverlap("undo", []string{"E1"}) == nil {
		t.Fatal("changed an approved plan")
	}
	*now = day(4, 9, 5)
	start(t, e) // the accepted overlap passes the run-time check
	until(t, e, "incidents", func() bool { return len(d.Phases[0].Items) == 3 && d.Phases[0].Status != PhaseCreating })
	if m.count("POST /incidents") != 3 || len(d.Phases[0].Overlaps) != 1 || len(d.Plan.Overlaps) != 0 {
		t.Fatal(m.count("POST /incidents"), d.Phases[0].Overlaps, d.Plan.Overlaps)
	}
}

func TestRemovingAPolicyClearsItsOverlap(t *testing.T) {
	m, e, d, _ := overlapDrill(t)
	if err := e.SetOverlap("remove", []string{"E2"}); err != nil {
		t.Fatal(err)
	}
	if len(d.Plan.Overlaps) != 0 || d.planEP("E2").FailReason != reasonRemoved || len(d.Phases[0].EPIDs) != 2 {
		t.Fatalf("%+v %+v", d.Plan.Overlaps, d.planEP("E2"))
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	if m.writes() != 0 {
		t.Fatal("deciding overlaps wrote to PagerDuty")
	}
}
