package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEPMembersIncludesEveryoneNotJustOnCall(t *testing.T) {
	replies := map[string]string{
		"/users": `{"users":[{"id":"U1","name":"Ann","email":"ann@example.com"},{"id":"U2","name":"Bob","email":"bob@example.com"},{"id":"U3","name":"Cat","email":"cat@example.com"},{"id":"U4","name":"Dee","email":"dee@example.com"}]}`,
		"/v3/schedules/S1": `{"schedule":{"rotations":[{"events":[
			{"effective_until":null,"assignment_strategy":{"members":[{"user_id":"U2"},{"user_id":"U1"},{"user_id":null}]}},
			{"effective_until":"2020-01-01T00:00:00Z","assignment_strategy":{"members":[{"user_id":"U4"}]}}]}]}}`,
		"/teams/T9/members": `{"members":[{"user":{"id":"U3"}},{"user":{"id":"GONE"}}]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := replies[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.base = srv.URL

	var eps []EscalationPolicy
	if err := json.Unmarshal([]byte(`[
		{"id":"E1","escalation_rules":[{"targets":[{"id":"U1","type":"user_reference"}]},{"targets":[{"id":"S1","type":"schedule_v3_reference"},{"id":"T9","type":"team_reference"}]}]},
		{"id":"E2","escalation_rules":[]}]`), &eps); err != nil {
		t.Fatal(err)
	}
	got, err := epMembers(context.Background(), c, eps, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range got["E1"] {
		names = append(names, m.Name+" "+m.Email)
	}
	want := "(not found in PagerDuty: GONE) |Ann ann@example.com|Bob bob@example.com|Cat cat@example.com"
	if strings.Join(names, "|") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(names, "|"), want)
	}
	if got["E2"] == nil || len(got["E2"]) != 0 {
		t.Fatalf("E2: %#v", got["E2"])
	}

	d := &Drill{Plan: Plan{EPs: []*PlanEP{{Name: "B", Members: got["E1"]}, {Name: "A", Members: got["E2"]}, {Name: "C"}}}}
	s := epUsersSheet(d)
	if len(s.rows) != 6 || s.rows[0][0] != "A" || s.rows[2][3] != "ann@example.com" || !strings.Contains(s.rows[5][2].(string), "not recorded") {
		t.Fatalf("%v", s.rows)
	}
}
