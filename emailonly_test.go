package main

import (
	"reflect"
	"testing"
)

// The example from the request: A and B have only email set up and are both on
// an email-only team; B is also on a team that needs SMS/phone/push.
func TestResponderTeamsEmailOnly(t *testing.T) {
	teams := []Team{{ID: "T1", Name: "Email team"}, {ID: "T2", Name: "Ops"}, {ID: "T3", Name: "Apps"}}
	members := [][]Member{
		{{User: Ref{ID: "A"}}, {User: Ref{ID: "B"}}, {User: Ref{ID: "O"}, Role: "observer"}},
		{{User: Ref{ID: "B"}}, {User: Ref{ID: "C"}}},
		{{User: Ref{ID: "C"}}, {User: Ref{ID: "X"}}},
	}
	eligible := toSet([]string{"A", "B", "C", "O"}) // X is excluded
	got := responderTeams(teams, members, eligible, toSet([]string{"T1"}))
	want := map[string][]string{
		"A": {},              // only email-only: ready, not listed
		"B": {"Ops"},         // checked and listed for Ops only
		"C": {"Ops", "Apps"}, // no email-only team: unchanged
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// with no email-only teams every team needs a rule
	if got := responderTeams(teams, members, eligible, nil); !reflect.DeepEqual(got["B"], []string{"Email team", "Ops"}) || len(got["A"]) != 1 {
		t.Fatalf("%v", got)
	}
}
