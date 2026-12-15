package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func movePlan(t *testing.T) (*mockPD, *Engine, *Drill) {
	t.Helper()
	m := newMock(t, map[string][]string{"E1": {"U1"}, "E2": {"U2"}, "E3": {"U3"}}, "E1", "E2", "E3")
	e := testEngine(t, m, t.TempDir())
	req := testRequest
	req.PhaseCount = 2
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	return m, e, d
}

func has(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func TestMovePolicyToALaterPhase(t *testing.T) {
	m, e, d := movePlan(t)
	ctx := context.Background()
	if len(d.Phases) != 2 {
		t.Fatalf("%d phases", len(d.Phases))
	}
	id := d.Phases[0].EPIDs[0]
	seed := d.Plan.Seed
	if err := e.MoveEP(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if !has(d.Phases[1].EPIDs, id) || has(d.Phases[0].EPIDs, id) || d.planEP(id).Phase != 2 {
		t.Fatalf("not moved: %+v %+v", d.Phases[0].EPIDs, d.Phases[1].EPIDs)
	}
	if d.Status != StatusAwaiting || d.Plan.Seed == seed || d.Plan.ApprovedAt != nil {
		t.Fatalf("the plan must be approved again: %s", d.Status)
	}
	if e.StartPhase(ctx) == nil {
		t.Fatal("a phase started before the changed plan was approved")
	}
	if len(d.planEP(id).Users) == 0 {
		t.Fatal("on-calls were not read for the new phase")
	}
	if m.writes() != 0 {
		t.Fatal("moving a policy wrote to PagerDuty")
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
}

func TestMovingTheLastPolicyOutDropsThePhase(t *testing.T) {
	_, e, d := movePlan(t)
	ctx := context.Background()
	only := d.Phases[1].EPIDs
	if len(only) != 1 {
		t.Fatalf("phase 2 has %v", only)
	}
	if err := e.MoveEP(ctx, only[0], 1); err != nil {
		t.Fatal(err)
	}
	if len(d.Phases) != 1 || len(d.Phases[0].EPIDs) != 3 {
		t.Fatalf("%d phases", len(d.Phases))
	}
}

func TestLeaveOutAndAddBack(t *testing.T) {
	m, e, d := movePlan(t)
	ctx := context.Background()
	id := d.Phases[0].EPIDs[0]
	if err := e.MoveEP(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	ep := d.planEP(id)
	if ep.FailReason != reasonLeftOut || ep.Phase != 0 || has(d.Phases[0].EPIDs, id) {
		t.Fatalf("%+v", ep)
	}
	if e.MoveEP(ctx, id, 0) == nil {
		t.Fatal("left out twice")
	}
	if err := e.MoveEP(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if ep.FailReason != "" || ep.Phase != 2 || !has(d.Phases[1].EPIDs, id) {
		t.Fatalf("%+v", ep)
	}
	if m.writes() != 0 {
		t.Fatal("wrote to PagerDuty")
	}
}

func TestMoveRefusals(t *testing.T) {
	_, e, d := movePlan(t)
	ctx := context.Background()
	id := d.Phases[0].EPIDs[0]
	for name, f := range map[string]func() error{
		"unknown policy": func() error { return e.MoveEP(ctx, "nope", 2) },
		"same phase":     func() error { return e.MoveEP(ctx, id, 1) },
		"no such phase":  func() error { return e.MoveEP(ctx, id, 9) },
	} {
		if err := f(); err == nil {
			t.Fatal(name, "was allowed")
		}
	}
	d.planEP(d.Phases[1].EPIDs[0]).FailReason = reasonNoOncalls
	if err := e.MoveEP(ctx, d.Phases[1].EPIDs[0], 1); err == nil {
		t.Fatal("moved a failed policy")
	}
	// a phase that has started cannot be changed, and none can while one runs
	d.Phases[0].Status = PhaseWaiting
	if err := e.MoveEP(ctx, d.Phases[1].EPIDs[0], 0); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatal("changed the plan while a phase was running:", err)
	}
	d.Phases[0].Status = PhaseDone
	if err := e.MoveEP(ctx, id, 2); err == nil || !strings.Contains(err.Error(), "already started") {
		t.Fatal("moved a policy out of a phase that ran:", err)
	}
}

func TestMoveInAScheduledDrill(t *testing.T) {
	m := newMock(t, map[string][]string{"E1": {"U1"}, "E2": {"U2"}, "E3": {"U3"}}, "E1", "E2", "E3")
	e := testEngine(t, m, t.TempDir())
	now := day(1, 8, 0)
	e.now = func() time.Time { return now }
	req := testRequest
	req.PhaseCount = 2
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-04-2027", Windows: []string{"01-04-2027 09:00-11:00", "01-04-2027 13:00-15:00"}}
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if len(d.Phases) != 2 {
		t.Fatalf("%d phases", len(d.Phases))
	}
	id := d.Phases[0].EPIDs[0]
	if err := e.MoveEP(context.Background(), id, 2); err != nil {
		t.Fatal(err)
	}
	if !has(d.Phases[1].EPIDs, id) || len(d.planEP(id).Primary) == 0 {
		t.Fatalf("%+v", d.planEP(id))
	}
	now = day(4, 12, 0) // the first slot is over; the second is still to come
	late := d.Phases[1].EPIDs[0]
	by := day(4, 11, 0)
	d.Phases[0].StartBy = &by
	if err := e.MoveEP(context.Background(), late, 1); err == nil {
		t.Fatal("moved into a phase that can no longer start")
	}
}
