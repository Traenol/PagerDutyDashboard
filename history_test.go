package main

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func histReport(day, start, target string, notReady float64) *Report {
	return &Report{Day: day, SeasonStart: start, TargetDate: target, RedBelow: 60, AmberBelow: 95, Metrics: []Metric{
		{Key: "notification", Name: "Notification Readiness", Unit: "responders", Num: 100 - notReady, Den: 100},
		{Key: "services", Name: "Services", Unit: "services need attention", Info: true, Num: 3, Den: 40},
	}}
}

func TestHistorySameDayOverwritesAndSeasonsStaySeparate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.json")
	h, err := NewHistoryStore(path)
	if err != nil {
		t.Fatal(err)
	}
	const a1, a2 = "11-23-2026", "01-15-2027"
	for _, r := range []*Report{
		histReport("2026-11-01", a1, a2, 40),
		histReport("2026-11-02", a1, a2, 30),
		histReport("2026-11-02", a1, a2, 25), // second run that day
		histReport("2026-11-02", "11-23-2027", "01-15-2028", 99),
	} {
		if err := h.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	if h, err = NewHistoryStore(path); err != nil { // survives a restart
		t.Fatal(err)
	}
	s := h.Season(a1, a2)
	if len(s.Days) != 2 || s.Days[0].Date != "2026-11-01" || s.Days[1].Metrics[0].Remaining != 25 {
		t.Fatalf("%+v", s.Days)
	}
	if m := s.Days[1].Metrics[1]; m.Remaining != 3 || m.Total != 40 {
		t.Fatalf("services: %+v", m)
	}
	if other := h.Season("11-23-2027", "01-15-2028"); len(other.Days) != 1 || other.Days[0].Metrics[0].Remaining != 99 {
		t.Fatalf("other season: %+v", other.Days)
	}
	if err := h.Save(&Report{}); err == nil {
		t.Fatal("saved a report without a date")
	}
}

func TestBurndownIdealLine(t *testing.T) {
	s := SeasonHistory{SeasonStart: "11-23-2026", TargetDate: "01-15-2027", Days: []Snapshot{
		{Date: "2026-11-13", Metrics: []HistoryMetric{{Key: "k", Name: "K", Remaining: 20, Total: 50}}},
		{Date: "2026-11-18", Metrics: []HistoryMetric{{Key: "k", Name: "K", Remaining: 12, Total: 55}}},
	}}
	b := BuildBurndown(s)
	if !b.HasIdeal || b.Deadline != "2026-11-23" || strings.Join(b.Dates, ",") != "2026-11-13,2026-11-18,2026-11-23" {
		t.Fatalf("%+v", b)
	}
	m := b.Metrics[0]
	if *m.Ideal[0] != 20 || *m.Ideal[1] != 10 || *m.Ideal[2] != 0 || m.Remaining[2] != nil || *m.Total[1] != 55 {
		t.Fatalf("ideal %v %v %v", *m.Ideal[0], *m.Ideal[1], *m.Ideal[2])
	}

	// history that starts on or after the season start has no ideal line
	s.Days[0].Date, s.Days[1].Date = "2026-12-07", "2026-12-08"
	b = BuildBurndown(s)
	if b.HasIdeal || b.Metrics[0].Ideal != nil || len(b.Dates) != 2 || !strings.Contains(b.Note, "no ideal line") {
		t.Fatalf("%+v", b)
	}
	if b = BuildBurndown(SeasonHistory{SeasonStart: "11-23-2026"}); len(b.Metrics) != 0 || b.Note == "" {
		t.Fatalf("empty: %+v", b)
	}
}

// A review decision rewrites the snapshot of the day the report ran.
func TestReviewDecisionUpdatesTodaysSnapshot(t *testing.T) {
	dir := t.TempDir()
	reviews, _ := NewReviewStore(filepath.Join(dir, "r.json"))
	history, _ := NewHistoryStore(filepath.Join(dir, "h.json"))
	a := &app{store: NewStore(filepath.Join(dir, "s.json")), reviews: reviews, history: history}
	rep := &Report{Day: "2026-12-07", SeasonStart: "11-23-2026", TargetDate: "01-15-2027", RedBelow: 60, AmberBelow: 95,
		Metrics: []Metric{{Key: "completeness", Name: "Schedule Completeness", Unit: "hours", Num: 140, Den: 300,
			Reviews: []ReviewRow{{ID: "P1", missing: 160}}, rawNum: 140, rawDen: 300,
			Tables: []Table{{Columns: []string{"Policy"}, Rows: [][]any{{"one"}}}}}}}
	a.job.report = rep
	a.saveHistory(rep)
	if got := history.Season("11-23-2026", "01-15-2027").Days[0].Metrics[0].Remaining; got != 160 {
		t.Fatal("before the decision:", got)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/schedule-review", strings.NewReader(`{"id":"P1","status":"exempt"}`))
	req.Header.Set("X-Requested-With", "pd-readiness")
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	s := history.Season("11-23-2026", "01-15-2027")
	if len(s.Days) != 1 || s.Days[0].Metrics[0].Remaining != 0 {
		t.Fatalf("after the decision: %+v", s.Days)
	}
	// the history endpoint serves the report's season
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/history", nil))
	if !strings.Contains(w.Body.String(), `"dates":["2026-12-07"]`) {
		t.Fatal(w.Body.String())
	}
}

func TestWorkbookHasBurndownCharts(t *testing.T) {
	rep := histReport("2026-11-18", "11-23-2026", "01-15-2027", 10)
	for i := range rep.Metrics {
		rep.Metrics[i].Tables = []Table{{Columns: []string{"A"}}}
	}
	b := BuildBurndown(SeasonHistory{SeasonStart: "11-23-2026", TargetDate: "01-15-2027", Days: []Snapshot{
		{Date: "2026-11-13", Metrics: []HistoryMetric{{Key: "notification", Name: "Notification Readiness", Unit: "responders", Remaining: 20, Total: 100}, {Key: "services", Name: "Services", Remaining: 3, Total: 40}}},
		{Date: "2026-11-18", Metrics: []HistoryMetric{{Key: "notification", Name: "Notification Readiness", Unit: "responders", Remaining: 10, Total: 100}, {Key: "services", Name: "Services", Remaining: 2, Total: 40}}},
	}})
	data, err := BuildWorkbook(rep, b)
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	sheets := strings.Join(f.GetSheetList(), "|")
	if !strings.HasPrefix(sheets, "Summary|Burndown|Burndown data|") {
		t.Fatal(sheets)
	}
	if v, _ := f.GetCellValue(burnData, "B1"); v != "Notification Readiness remaining" {
		t.Fatal(v)
	}
	if v, _ := f.GetCellValue(burnData, "D4"); v != "0" { // the ideal on the season start
		t.Fatal("ideal:", v)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	charts := 0
	for _, zf := range zr.File {
		if strings.HasPrefix(zf.Name, "xl/charts/chart") {
			charts++
		}
	}
	if charts != 2 {
		t.Fatal("charts:", charts)
	}
	// no history: the sheet explains, no charts
	if _, err := BuildWorkbook(rep, BuildBurndown(SeasonHistory{SeasonStart: "11-23-2026"})); err != nil {
		t.Fatal(err)
	}
}
