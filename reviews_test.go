package main

import (
	"path/filepath"
	"testing"
)

// An exempt holiday window must not exempt other windows or the schedule row.
func TestReviewsAreSeparatePerRow(t *testing.T) {
	st, err := NewReviewStore(filepath.Join(t.TempDir(), "r.json"))
	if err != nil {
		t.Fatal(err)
	}
	metric := func(key string, ids ...string) Metric {
		m := Metric{Key: key, rawDen: 100}
		for _, id := range ids {
			m.Reviews = append(m.Reviews, ReviewRow{ID: id, missing: 10})
		}
		return m
	}
	rep := &Report{Metrics: []Metric{metric("holiday", "holiday:P1:Christmas", "holiday:P1:New Years"), metric("completeness", "P1")}}
	row, ok := findReviewRow(rep, "holiday:P1:Christmas")
	if !ok {
		t.Fatal("row not found")
	}
	if err := st.Set(row, reviewExempt, "me"); err != nil {
		t.Fatal(err)
	}
	got := st.Apply(rep)
	h, c := got.Metrics[0], got.Metrics[1]
	if h.Num != 10 || h.Reviews[0].Status != reviewExempt || h.Reviews[1].Status != reviewPending || c.Num != 0 || c.Reviews[0].Status != reviewPending {
		t.Fatalf("holiday %+v completeness %+v", h, c)
	}
}

func TestScheduleReviews(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.json")
	st, err := NewReviewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// 3 policies of 100 hours each: one full, two at 20 hours (not listed rows have no review)
	rows := []ReviewRow{
		{ID: "P1", Status: reviewPending, schedules: []string{"S1"}, missing: 80},
		{ID: "P2", Status: reviewPending, missing: 80},
	}
	rep := &Report{RedBelow: 60, AmberBelow: 95, Metrics: []Metric{{Key: "completeness", Num: 140, Den: 300, Pct: 46.7, Status: "red",
		Reviews: rows, rawNum: 140, rawDen: 300, Tables: []Table{{Columns: []string{"Policy"}, Rows: [][]any{{"one"}, {"two"}}}}}}}

	check := func(num, pct float64, status string, want ...string) {
		t.Helper()
		m := st.Apply(rep).Metrics[0]
		if m.Num != num || m.Pct != pct || m.Status != status {
			t.Fatalf("got %v %v %s, want %v %v %s", m.Num, m.Pct, m.Status, num, pct, status)
		}
		tb := withReviewColumns(m.Tables[0], m.Reviews)
		for i, w := range want {
			if got := tb.Rows[i][1]; got != w {
				t.Fatalf("row %d status %v, want %s", i, got, w)
			}
		}
	}
	set := func(i int, status string) {
		t.Helper()
		if err := st.Set(rows[i], status, "me"); err != nil {
			t.Fatal(err)
		}
	}
	check(140, 46.7, "red", "Pending", "Pending")
	set(0, reviewExempt)
	check(220, 73.3, "amber", "Exempt", "Pending")
	set(1, reviewNonExempt)
	check(220, 73.3, "amber", "Exempt", "Non-Exempt")
	set(1, reviewExempt)
	check(300, 100, "green", "Exempt", "Exempt")
	if rep.Metrics[0].Num != 140 || rep.Metrics[0].Reviews[0].Status != reviewPending {
		t.Fatal("Apply changed the stored report")
	}

	// survives a restart
	if st, err = NewReviewStore(path); err != nil {
		t.Fatal(err)
	}
	check(300, 100, "green", "Exempt", "Exempt")

	// a new schedule on an exempt policy needs another review
	rows[0].schedules = []string{"S1", "S-new"}
	check(220, 73.3, "amber", "Pending", "Exempt")
	if st.Apply(rep).Metrics[0].Reviews[0].Note == "" {
		t.Fatal("no note explaining why it is pending again")
	}
	// a removed schedule does not
	rows[0].schedules = nil
	check(300, 100, "green", "Exempt", "Exempt")

	set(0, reviewPending)
	set(1, reviewPending)
	check(140, 46.7, "red", "Pending", "Pending")
	if err := st.Set(rows[0], "bogus", "me"); err == nil {
		t.Fatal("bad status accepted")
	}
}

// A few minutes missing out of many hours must not read 100%; marking every
// gap exempt does.
func TestNoHundredPercentWhileHoursMissing(t *testing.T) {
	for _, c := range []struct {
		num, den, want float64
	}{{749990, 750000, 99.9}, {749999.99, 750000, 99.9}, {750000, 750000, 100}, {749999.9995, 750000, 100}, {97.36, 100, 97.4}, {0, 0, 0}} {
		if got := pct1(c.num, c.den); got != c.want {
			t.Errorf("pct1(%v, %v) = %v, want %v", c.num, c.den, got, c.want)
		}
	}
	st, err := NewReviewStore(filepath.Join(t.TempDir(), "r.json"))
	if err != nil {
		t.Fatal(err)
	}
	rows := []ReviewRow{{ID: "P1", missing: 0.1}, {ID: "P2", missing: 0.2}}
	rep := &Report{RedBelow: 60, AmberBelow: 95, Metrics: []Metric{{Key: "completeness", Num: 1e6, Den: 1e6, Pct: 99.9, Status: "green",
		Reviews: rows, rawNum: 1e6 - 0.3, rawDen: 1e6, Tables: []Table{{Columns: []string{"Policy"}, Rows: [][]any{{"one"}, {"two"}}}}}}}
	if err := st.Set(rows[0], reviewExempt, "me"); err != nil {
		t.Fatal(err)
	}
	if m := st.Apply(rep).Metrics[0]; m.Pct != 99.9 {
		t.Fatalf("one gap still pending: %v", m.Pct)
	}
	if err := st.Set(rows[1], reviewExempt, "me"); err != nil {
		t.Fatal(err)
	}
	if m := st.Apply(rep).Metrics[0]; m.Pct != 100 {
		t.Fatalf("all gaps exempt: %v", m.Pct)
	}
}

func TestCapPct(t *testing.T) {
	for _, c := range []struct{ in, want float64 }{{99.97, 99.9}, {99.95, 99.9}, {99.94, 99.9}, {100, 100}, {(100 + 100 + 99.9) / 3, 99.9}, {97.36, 97.4}, {0, 0}} {
		if got := capPct(c.in); got != c.want {
			t.Errorf("capPct(%v) = %v, want %v", c.in, got, c.want)
		}
	}
	// drill: 1999 of 2000 acknowledged is not 100%
	tl := newTally("T")
	tl.Reviewed, tl.Acknowledged, tl.Resolved = 2000, 1999, 2000
	if s := tl.finish(); *s.PctAcknowledged != 99.9 || *s.PctResolved != 100 {
		t.Fatal(*s.PctAcknowledged, *s.PctResolved)
	}
}
