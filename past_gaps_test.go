package main

import (
	"reflect"
	"testing"
	"time"
)

func TestPastGapsCountAsCovered(t *testing.T) {
	at := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	season := span{at(1, 0), at(31, 0)}
	// gaps: all of Dec 1 (over), Dec 11 to 13 (open on the 12th), Dec 20 (to come)
	cov := []span{{at(2, 0), at(11, 0)}, {at(13, 0), at(20, 0)}, {at(21, 0), at(31, 0)}}
	before := append([]span(nil), cov...)
	got := gaps(season, pastAsCovered(cov, season.s, at(12, 12)))
	want := []span{{at(12, 12), at(13, 0)}, {at(20, 0), at(21, 0)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if !reflect.DeepEqual(cov, before) {
		t.Fatalf("input changed: %v", cov)
	}
	// before the season nothing is past
	if n := len(gaps(season, pastAsCovered(cov, season.s, season.s.AddDate(0, 0, -5)))); n != 3 {
		t.Fatalf("before season: %d gaps", n)
	}
	// after it, nothing is left
	if g := gaps(season, pastAsCovered(nil, season.s, season.e.AddDate(0, 0, 1))); len(clip(g, season)) != 0 {
		t.Fatalf("after season: %v", g)
	}
}
