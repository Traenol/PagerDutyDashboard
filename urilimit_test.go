package main

import (
	"context"
	"fmt"
	"testing"
)

// Hundreds of selected teams must not make a URL PagerDuty rejects.
func TestPoliciesWithManyTeams(t *testing.T) {
	m := newMock(t, map[string][]string{}, "E1", "E2")
	c := NewClient("k")
	c.base = m.srv.URL
	ids := []string{"T1"}
	for i := 0; i < 500; i++ {
		ids = append(ids, fmt.Sprintf("PTEAM%02d", i))
	}
	got, err := policies(context.Background(), c, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d policies, want 2", len(got))
	}
}
