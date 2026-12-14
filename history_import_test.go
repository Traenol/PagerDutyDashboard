package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// exportedReport builds a readiness report workbook the way the app exports it.
func exportedReport(t *testing.T, generated, window string, notReady float64) []byte {
	t.Helper()
	rep := &Report{GeneratedAt: generated, Window: window, RedBelow: 60, AmberBelow: 95}
	for _, m := range []Metric{
		{Key: "notification", Name: "Notification Readiness", Unit: "responders", Num: 400 - notReady, Den: 400},
		{Key: "holiday", Name: "Holiday Coverage", Unit: "hours", Num: 8250.5, Den: 9000},
		{Key: "services", Name: "Services", Unit: "services need attention", Info: true, Num: 15, Den: 300},
	} {
		m.Tables = []Table{{Columns: []string{"A"}}}
		rep.Metrics = append(rep.Metrics, m)
	}
	b, err := BuildWorkbook(rep, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const win = "11-23-2026 00:00 EST → 01-16-2027 00:00 EST"

func TestParseExportedReport(t *testing.T) {
	d, err := parseReportXLSX("r.xlsx", exportedReport(t, "11-10-2026 14:05 EST", win, 60))
	if err != nil {
		t.Fatal(err)
	}
	if d.start != "11-23-2026" || d.target != "01-15-2027" || d.snap.Date != "2026-11-10" || d.at != "2026-11-10 14:05" || d.snap.Source != sourceReport {
		t.Fatalf("%+v", d)
	}
	m := d.snap.Metrics
	if m[0].Remaining != 60 || m[0].Total != 400 || m[0].Pct != 85 || m[1].Remaining != 749.5 || len(m) != 2 { // Services is ignored
		t.Fatalf("%+v", m)
	}
	if _, err := parseReportXLSX("x.xlsx", []byte("not excel")); err == nil {
		t.Fatal("read a bad file")
	}
}

func TestParseManualCSV(t *testing.T) {
	csv := "\xef\xbb\xbfDate,Metric,Total,Remaining,Done,Percent,Season_Start,Target_Date\n" +
		"10/1/2026,Notification Readiness,400,80,,,,\n" +
		"10-01-2026,escalation,170,,150,,,\n" +
		"2026-10-01,Holiday Coverage,9000,,,90%,,\n" +
		"10-01-2026,Team Readiness,200,,,90,,\n" +
		"10-01-2026,Notification Readiness,400,70,,,,\n" + // later row wins
		",Team Readiness,,,,,11-23-2026,01-15-2027\n" + // template row: skipped
		"10-08-2026,Team Readiness,200,30,,,11-23-2025,01-15-2026\n" +
		"10-09-2026,Bogus,1,1,,,,\n" +
		"10-09-2026,Services,300,12,,,,\n" +
		"10-09-2026,Team Readiness,200,250,,,,\n" +
		"13-45-2026,Team Readiness,200,2,,,,\n"
	days, errs := parseManualCSV("m.csv", []byte(csv), "11-23-2026", "01-15-2027")
	if len(errs) != 4 {
		t.Fatalf("errors: %+v", errs)
	}
	for i, want := range []string{"line 9: unknown metric", "line 10: unknown metric", "line 11: remaining work", "line 12: date"} {
		if !strings.HasPrefix(errs[i].Detail, want) {
			t.Fatalf("error %d: %s", i, errs[i].Detail)
		}
	}
	if len(days) != 2 {
		t.Fatalf("days: %+v", days)
	}
	d := days[0]
	if d.snap.Date != "2026-10-01" || d.start != "11-23-2026" || d.snap.Source != sourceManual || len(d.snap.Metrics) != 4 {
		t.Fatalf("%+v", d)
	}
	if m := d.snap.Metrics; m[0].Remaining != 70 || m[1].Remaining != 20 || m[2].Remaining != 900 || m[3].Key != "team" || m[3].Remaining != 20 {
		t.Fatalf("%+v", m)
	}
	if days[1].start != "11-23-2025" || days[1].snap.Metrics[0].Remaining != 30 {
		t.Fatalf("%+v", days[1])
	}
	// the template parses to nothing to import
	if days, errs := parseManualCSV("t.csv", ManualTemplate("11-23-2026", "01-15-2027"), "", ""); len(days) != 0 || len(errs) != 1 || errs[0].Detail != "no filled-in rows" {
		t.Fatalf("%+v %+v", days, errs)
	}
}

func TestImportKeepsRunDaysAndLatestWins(t *testing.T) {
	h, _ := NewHistoryStore(filepath.Join(t.TempDir(), "h.json"))
	if err := h.Save(histReport("2026-11-10", "11-23-2026", "01-15-2027", 5)); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"run-day.xlsx": exportedReport(t, "11-10-2026 09:00 EST", win, 99), // a review run saved this day
		"early.xlsx":   exportedReport(t, "11-11-2026 08:00 EST", win, 50),
		"late.xlsx":    exportedReport(t, "11-11-2026 16:30 EST", win, 40),
		"manual.csv":   []byte("date,metric,total,remaining\n11-01-2026,Notification Readiness,400,90\n11-11-2026,Notification Readiness,400,1\n"),
		"notes.txt":    []byte("x"),
	}
	names := []string{"run-day.xlsx", "early.xlsx", "late.xlsx", "manual.csv", "notes.txt"}
	res, err := h.importFiles(files, names, "11-23-2026", "01-15-2027")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range res {
		got[r.File+" "+r.Date] = r.Outcome
	}
	want := map[string]string{
		"run-day.xlsx 11-10-2026": "skipped", "early.xlsx 11-11-2026": "skipped", "late.xlsx 11-11-2026": "imported",
		"manual.csv 11-01-2026": "imported", "manual.csv 11-11-2026": "skipped", "notes.txt ": "error",
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", res)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: %s (all: %+v)", k, got[k], res)
		}
	}
	s := h.Season("11-23-2026", "01-15-2027")
	if len(s.Days) != 3 || s.Days[0].Source != sourceManual || s.Days[1].Source != sourceRun || s.Days[1].Metrics[0].Remaining != 5 ||
		s.Days[2].Source != sourceReport || s.Days[2].Metrics[0].Remaining != 40 {
		t.Fatalf("%+v", s.Days)
	}
	// importing again replaces imported days, still not the run day
	res, _ = h.importFiles(map[string][]byte{"early.xlsx": files["early.xlsx"]}, []string{"early.xlsx"}, "", "")
	if len(res) != 1 || res[0].Outcome != "replaced" || h.Season("11-23-2026", "01-15-2027").Days[2].Metrics[0].Remaining != 50 {
		t.Fatalf("%+v", res)
	}
	// a run on an imported day replaces it
	if err := h.Save(histReport("2026-11-11", "11-23-2026", "01-15-2027", 7)); err != nil {
		t.Fatal(err)
	}
	if d := h.Season("11-23-2026", "01-15-2027").Days[2]; d.Source != sourceRun || d.Metrics[0].Remaining != 7 {
		t.Fatalf("%+v", d)
	}
	b := BuildBurndown(h.Season("11-23-2026", "01-15-2027"))
	if strings.Join(strings.Fields(strings.Join(b.Sources, " ")), ",") != "manual,run,run" { // days without data are blank
		t.Fatal(b.Sources)
	}
}

func TestImportEndpoint(t *testing.T) {
	dir := t.TempDir()
	reviews, _ := NewReviewStore(filepath.Join(dir, "r.json"))
	history, _ := NewHistoryStore(filepath.Join(dir, "h.json"))
	a := &app{store: NewStore(filepath.Join(dir, "s.json")), reviews: reviews, history: history}
	showBurndown(t, a, true)
	st := a.store.Get()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("files", "manual.csv")
	fw.Write([]byte("date,metric,total,remaining\n" + "11-01-2026,Team Readiness,200,12\n"))
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/history/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Requested-With", "pd-readiness")
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"imported"`) || !strings.Contains(w.Body.String(), `"sources":["manual"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(history.Season(st.SeasonStart, st.TargetDate).Days) != 1 {
		t.Fatal("not saved in the Settings season")
	}
	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/history/template.csv", nil))
	if !strings.HasPrefix(w.Body.String(), "date,metric,total,remaining,done,percent,season_start,target_date\n,Notification Readiness,,,,,"+st.SeasonStart) {
		t.Fatal(w.Body.String())
	}
}
