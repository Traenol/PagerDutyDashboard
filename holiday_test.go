package main

import (
	"reflect"
	"testing"
	"time"
)

func TestHolidayWindowsLimitedToSeason(t *testing.T) {
	s := Settings{SeasonStart: "12-03-2026", TargetDate: "01-15-2027", HolidayWindows: []Window{
		{"Thanksgiving", "11-26-2026", "11-29-2026"}, // before
		{"Starts early", "12-01-2026", "12-04-2026"}, // trimmed
		{"Christmas", "12-24-2026", "12-27-2026"},
		{"Ends late", "01-15-2027", "01-18-2027"}, // trimmed
		{"MLK", "01-16-2027", "01-18-2027"},       // after
	}}
	_, _, wins, err := resolveDates(s, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range wins {
		got = append(got, w.Name+" "+w.s.Format("01-02")+" "+w.e.Format("01-02"))
	}
	want := []string{"Starts early 12-03 12-05", "Christmas 12-24 12-28", "Ends late 01-15 01-16"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
}
