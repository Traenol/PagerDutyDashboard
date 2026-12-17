package main

import (
	"context"
	"testing"
)

// runToEnd runs every phase of the approved drill and ends it.
func runToEnd(t *testing.T, e *Engine, d *Drill) {
	t.Helper()
	for {
		e.mu.Lock()
		next := d.nextPhase()
		e.mu.Unlock()
		if next == nil {
			break
		}
		start(t, e)
		n := next.Number
		until(t, e, "phase done", func() bool { return d.Phases[n-1].Status == PhaseDone })
	}
	if err := e.End(""); err != nil {
		t.Fatal(err)
	}
	until(t, e, "ended", func() bool { return d.Status == StatusEnded })
}

func (m *mockPD) dropEP(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keep []string
	for _, ep := range m.eps {
		if ep != id {
			keep = append(keep, ep)
		}
	}
	m.eps = keep
}

func TestAddPhasesToAnEndedDrill(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	ctx := context.Background()
	d := approved(t, e)
	if e.AddPhases(ctx, d.ID, []string{"E1"}, nil) == nil {
		t.Fatal("added phases to a drill that has not ended")
	}
	runToEnd(t, e, d)
	if e.AddPhases(ctx, d.ID, nil, nil) == nil || e.AddPhases(ctx, d.ID, []string{"nope"}, nil) == nil {
		t.Fatal("accepted an empty or unknown selection")
	}
	before := len(d.Phases)
	if err := e.AddPhases(ctx, d.ID, []string{"E1"}, nil); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusAwaiting || d.EndedAt != nil || len(d.Phases) != before+1 || d.Phases[before].Status != PhasePending || len(d.Phases[before].EPIDs) != 1 || d.Phases[before].EPIDs[0] != "E1" {
		t.Fatalf("%s %d %+v", d.Status, len(d.Phases), d.Phases[len(d.Phases)-1])
	}
	if e.active() != d {
		t.Fatal("the reopened drill is not the active one")
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	runToEnd(t, e, d)
	r := d.Report
	if r.Overall.Incidents != 3 || r.Overall.Tested != 2 || r.Overall.InScope != 2 {
		t.Fatalf("every attempt counts, coverage counts each policy once: %+v", r.Overall)
	}
	if len(r.Incidents) != 3 || r.Incidents[2].Phase != before+1 || r.Incidents[2].EPID != "E1" {
		t.Fatalf("%+v", r.Incidents)
	}
}

func TestAddPhasesRefusesAnOutOfScopePolicy(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	d := approved(t, e)
	runToEnd(t, e, d)
	m.dropEP("E2")
	if err := e.AddPhases(context.Background(), d.ID, []string{"E2"}, nil); err == nil {
		t.Fatal("added a policy that left the selected teams")
	}
	if d.Status != StatusEnded {
		t.Fatal("a refused request changed the drill:", d.Status)
	}
}

func TestScopeCheckRemovesUntestedPolicies(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	ctx := context.Background()
	d := approved(t, e)
	m.dropEP("E2")
	res, err := e.CheckScope(ctx, "", false)
	if err != nil || len(res.Remove) != 1 || res.Remove[0].EPID != "E2" || res.Applied || len(d.Plan.EPs) != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = e.CheckScope(ctx, "", true)
	if err != nil || !res.Applied {
		t.Fatalf("%+v %v", res, err)
	}
	if len(d.Plan.EPs) != 1 || d.Plan.EPs[0].EPID != "E1" || d.Status != StatusAwaiting || d.Plan.ApprovedAt != nil {
		t.Fatalf("%d %s", len(d.Plan.EPs), d.Status)
	}
	for _, p := range d.Phases {
		for _, id := range p.EPIDs {
			if id == "E2" {
				t.Fatal("the removed policy is still in a phase")
			}
		}
	}
	if d.Report.Overall.InScope != 1 {
		t.Fatal("coverage still counts the removed policy:", d.Report.Overall.InScope)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	runToEnd(t, e, d)
	if len(m.incidents) != 1 {
		t.Fatal("paged a policy that was removed:", len(m.incidents))
	}
}

func TestScopeCheckKeepsTestedPolicies(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	d := approved(t, e)
	runToEnd(t, e, d)
	m.dropEP("E1")
	res, err := e.CheckScope(context.Background(), d.ID, true)
	if err != nil || len(res.Keep) != 1 || len(res.Remove) != 0 || res.Applied {
		t.Fatalf("%+v %v", res, err)
	}
	if len(d.Plan.EPs) != 2 || d.Report.Overall.Tested != 2 || d.Status != StatusEnded {
		t.Fatal("results of a tested policy were removed")
	}
}
