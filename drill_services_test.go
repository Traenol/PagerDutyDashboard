package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestUsersSheetAndTeamServices(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	raw := func(v map[string]any) json.RawMessage { b, _ := json.Marshal(v); return b }
	ref := func(id string) map[string]any {
		return map[string]any{"id": id, "type": "user_reference", "summary": "Name " + id}
	}
	notify := func(id string) json.RawMessage {
		return raw(map[string]any{"type": "notify_log_entry", "created_at": t0, "user": ref(id),
			"channel": map[string]any{"notification": map[string]any{"type": "push_notification", "status": "success"}}})
	}
	ack := func(id string, after time.Duration) json.RawMessage {
		return raw(map[string]any{"type": "acknowledge_log_entry", "created_at": t0.Add(after), "agent": ref(id), "channel": map[string]any{"type": "website"}})
	}
	item := func(ep, inc string, logs ...json.RawMessage) *Item {
		body, _ := json.Marshal(Incident{ID: inc, CreatedAt: t0})
		return &Item{EPID: ep, EPName: ep, TeamID: "T1", TeamName: "Team", IncidentID: inc, Gathered: &Gathered{Incident: body, LogEntries: logs}}
	}
	d := &Drill{
		Config: DrillConfig{TeamIDs: []string{"T1"}, TeamNames: []string{"Team"}},
		Plan: Plan{EPs: []*PlanEP{
			{EPID: "E1", Name: "E1", TeamName: "Team", Members: []EPMember{{"u1", "Ann", "ann@x.com"}, {"u2", "Bob", "bob@x.com"}}, Services: []Ref{{ID: "P2"}, {ID: "P1"}}},
			{EPID: "E2", Name: "E2", TeamName: "Team", Members: []EPMember{{"u1", "Ann", "ann@x.com"}}, Services: []Ref{{ID: "P1"}}},
		}},
		Phases: []*Phase{{Number: 1, StartedAt: &t0, Items: []*Item{
			item("E1", "i1", notify("u1"), notify("u2"), ack("u1", 90*time.Second)),
			item("E2", "i2", notify("u1"), ack("u1", 210*time.Second)),
		}}},
	}
	s := usersSheet(d, buildReport(d, t0).Incidents)
	if len(s.rows) != 2 {
		t.Fatalf("%+v", s.rows)
	}
	ann := 150.0 // the mean of 90 s and 210 s
	want := [][]any{
		{"Ann", "ann@x.com", "Team", "E1; E2", 2, 2, "i1; i2", "Yes; Yes", "Yes; Yes", minutes(&ann)},
		{"Bob", "bob@x.com", "Team", "E1", 1, 0, "i1", "Yes", "No", minutes(nil)},
	}
	for r, row := range want {
		for c, v := range row {
			if s.rows[r][c] != v {
				t.Errorf("row %d %s: got %v want %v", r, s.cols[c], s.rows[r][c], v)
			}
		}
	}
	if got := teamServiceIDs(d, "Team"); got != "P1; P2" {
		t.Fatal(got)
	}
	if got := teamID(d, "Team"); got != "T1" {
		t.Fatal(got)
	}
}

func TestPlanRecordsRealServicesOnly(t *testing.T) {
	m := twoEPs(t)
	m.services["REAL"] = &DrillService{ID: "REAL", Name: "real", EscalationPolicy: Ref{ID: "E1"}}
	m.services["TEMP"] = &DrillService{ID: "TEMP", Name: "left over", Description: "x pd-drill:abc:E1", EscalationPolicy: Ref{ID: "E1"}}
	e := testEngine(t, m, t.TempDir())
	if err := e.CreatePlan(context.Background(), testRequest); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	got := d.planEP("E1").Services
	if len(got) != 1 || got[0].ID != "REAL" || d.planEP("E2").Services == nil {
		t.Fatalf("%+v", got)
	}
}
