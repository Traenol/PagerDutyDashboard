package main

// Building burndown history from earlier results: readiness reports exported
// by this app (their Summary sheet), and a CSV filled in by hand for results
// from before the app. Imports never replace a day saved by a review run here.

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

// burnMetrics are the metrics in report order, with their burndown units.
var burnMetrics = []struct{ Key, Name, Unit string }{
	{"notification", "Notification Readiness", "responders"},
	{"escalation", "Escalation Redundancy", "policies"},
	{"holiday", "Holiday Coverage", "hours"},
	{"completeness", "Schedule Completeness", "hours"},
	{"team", "Team Readiness", "teams"},
}

func findBurnMetric(v string) (key, name, unit string, ok bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	for _, m := range burnMetrics {
		if v == m.Key || v == strings.ToLower(m.Name) {
			return m.Key, m.Name, m.Unit, true
		}
	}
	return "", "", "", false
}

// importDay is one day read from a file.
type importDay struct {
	file, start, target string
	at                  string // "YYYY-MM-DD HH:MM": the latest one of a date wins
	snap                Snapshot
}

type ImportResult struct {
	File    string `json:"file"`
	Date    string `json:"date,omitempty"`   // MM-DD-YYYY
	Season  string `json:"season,omitempty"` // MM-DD-YYYY to MM-DD-YYYY
	Outcome string `json:"outcome"`          // imported | replaced | skipped | error
	Detail  string `json:"detail,omitempty"`
}

func pctFromRemaining(key string, rem, total float64) float64 {
	if total <= 0 {
		return 0
	}
	return round1(pctOf(total-rem, total))
}

// parseReportXLSX reads the Summary sheet of a readiness report exported by
// this app: the Generated date, the season window and each metric's
// numerator and denominator.
func parseReportXLSX(name string, data []byte) (importDay, error) {
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		return importDay{}, fmt.Errorf("not a readable Excel file: %v", err)
	}
	defer f.Close()
	rows, err := f.GetRows("Summary")
	if err != nil || len(rows) < 3 {
		return importDay{}, errors.New("no Summary sheet: is this a readiness report from this app?")
	}
	cellAt := func(r, c int) string {
		if r < len(rows) && c < len(rows[r]) {
			return strings.TrimSpace(rows[r][c])
		}
		return ""
	}
	if cellAt(1, 0) != "Generated" || cellAt(2, 0) != "Season window" {
		return importDay{}, errors.New("the Summary sheet does not have Generated and Season window rows: is this a readiness report from this app?")
	}
	// Generated: 01-02-2006 15:04 MST
	gen := strings.Fields(cellAt(1, 1))
	if len(gen) < 2 {
		return importDay{}, fmt.Errorf("cannot read the Generated date %q", cellAt(1, 1))
	}
	day, err := time.Parse("01-02-2006 15:04", gen[0]+" "+gen[1])
	if err != nil {
		return importDay{}, fmt.Errorf("cannot read the Generated date %q", cellAt(1, 1))
	}
	// Season window: 11-23-2026 00:00 EST → 01-16-2027 00:00 EST (the end is
	// midnight after the target date)
	parts := strings.Split(cellAt(2, 1), "→")
	if len(parts) != 2 {
		return importDay{}, fmt.Errorf("cannot read the Season window %q", cellAt(2, 1))
	}
	ws, err1 := time.Parse("01-02-2006", strings.Fields(parts[0] + " x")[0])
	we, err2 := time.Parse("01-02-2006", strings.Fields(parts[1] + " x")[0])
	if err1 != nil || err2 != nil {
		return importDay{}, fmt.Errorf("cannot read the Season window %q", cellAt(2, 1))
	}
	out := importDay{file: name, start: ws.Format("01-02-2006"), target: we.AddDate(0, 0, -1).Format("01-02-2006"),
		at: day.Format("2006-01-02 15:04"), snap: Snapshot{Date: day.Format(dayLayout), Source: sourceReport}}
	head := -1
	for i := range rows {
		if cellAt(i, 0) == "Metric" && cellAt(i, 3) == "Numerator" && cellAt(i, 4) == "Denominator" {
			head = i
			break
		}
	}
	if head < 0 {
		return importDay{}, errors.New("the Summary sheet has no metric table")
	}
	for i := head + 1; i < len(rows) && cellAt(i, 0) != ""; i++ {
		key, mname, unit, ok := findBurnMetric(cellAt(i, 0))
		if !ok {
			continue // e.g. Services, in reports from before it was dropped
		}
		num, e1 := strconv.ParseFloat(cellAt(i, 3), 64)
		den, e2 := strconv.ParseFloat(cellAt(i, 4), 64)
		if e1 != nil || e2 != nil {
			return importDay{}, fmt.Errorf("%s: cannot read numerator %q and denominator %q", mname, cellAt(i, 3), cellAt(i, 4))
		}
		rem := round1(den - num)
		out.snap.Metrics = append(out.snap.Metrics, HistoryMetric{Key: key, Name: mname, Unit: unit,
			Remaining: rem, Total: den, Pct: pctFromRemaining(key, rem, den), Status: cellAt(i, 2)})
	}
	if len(out.snap.Metrics) == 0 {
		return importDay{}, errors.New("the Summary sheet lists no known metrics")
	}
	return out, nil
}

var csvColumns = []string{"date", "metric", "total", "remaining", "done", "percent", "season_start", "target_date"}

// parseDay accepts MM-DD-YYYY, M/D/YYYY (as Excel saves CSV dates) and
// YYYY-MM-DD.
func parseDay(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	for _, l := range []string{"01-02-2006", "1/2/2006", "1-2-2006", "2006-01-02"} {
		if t, err := time.Parse(l, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("date %q is not MM-DD-YYYY", v)
}

func parseNum(v string) (float64, bool, error) {
	v = strings.TrimSpace(strings.NewReplacer(",", "", "%", "").Replace(v))
	if v == "" {
		return 0, false, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, false, fmt.Errorf("%q is not a number", v)
	}
	return f, true, nil
}

// parseManualCSV reads results typed in by hand: one row per metric per day.
// Rows without a season use the season in Settings. Rows that only name a
// metric (as in the template) are skipped.
func parseManualCSV(name string, data []byte, defStart, defTarget string) ([]importDay, []ImportResult) {
	bad := func(line int, format string, a ...any) ImportResult {
		return ImportResult{File: name, Outcome: "error", Detail: fmt.Sprintf("line %d: ", line) + fmt.Sprintf(format, a...)}
	}
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, []ImportResult{{File: name, Outcome: "error", Detail: "not a readable CSV file: " + err.Error()}}
	}
	if len(recs) == 0 {
		return nil, []ImportResult{{File: name, Outcome: "error", Detail: "the file is empty"}}
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	for _, need := range []string{"date", "metric", "total"} {
		if _, ok := col[need]; !ok {
			return nil, []ImportResult{{File: name, Outcome: "error", Detail: "missing the " + need + " column; the columns are " + strings.Join(csvColumns, ", ")}}
		}
	}
	get := func(rec []string, c string) string {
		if i, ok := col[c]; ok && i < len(rec) {
			return strings.TrimSpace(rec[i])
		}
		return ""
	}
	days := map[string]*importDay{}
	var order []string
	var errs []ImportResult
	for n, rec := range recs[1:] {
		line := n + 2
		if get(rec, "date") == "" && get(rec, "total") == "" && get(rec, "remaining") == "" && get(rec, "done") == "" && get(rec, "percent") == "" {
			continue // blank, or a template row not filled in
		}
		day, err := parseDay(get(rec, "date"))
		if err != nil {
			errs = append(errs, bad(line, "%v", err))
			continue
		}
		key, mname, unit, ok := findBurnMetric(get(rec, "metric"))
		if !ok {
			names := []string{}
			for _, m := range burnMetrics {
				names = append(names, m.Name)
			}
			errs = append(errs, bad(line, "unknown metric %q: use one of %s", get(rec, "metric"), strings.Join(names, ", ")))
			continue
		}
		total, hasTotal, err := parseNum(get(rec, "total"))
		if err != nil || !hasTotal || total < 0 {
			errs = append(errs, bad(line, "total must be a number of zero or more"))
			continue
		}
		rem, hasRem, e1 := parseNum(get(rec, "remaining"))
		done, hasDone, e2 := parseNum(get(rec, "done"))
		pct, hasPct, e3 := parseNum(get(rec, "percent"))
		if err := errors.Join(e1, e2, e3); err != nil {
			errs = append(errs, bad(line, "%v", err))
			continue
		}
		switch {
		case hasRem:
		case hasDone:
			rem = total - done
		case hasPct:
			rem = total * (1 - pct/100)
		default:
			errs = append(errs, bad(line, "give remaining, done or percent"))
			continue
		}
		rem = round1(rem)
		if rem < 0 || rem > total {
			errs = append(errs, bad(line, "remaining work %.1f is not between 0 and the total %.1f", rem, total))
			continue
		}
		start, target := get(rec, "season_start"), get(rec, "target_date")
		if start == "" && target == "" {
			start, target = defStart, defTarget
		}
		ts, e1 := parseDay(start)
		tt, e2 := parseDay(target)
		if e1 != nil || e2 != nil || !ts.Before(tt) {
			errs = append(errs, bad(line, "season_start and target_date must both be MM-DD-YYYY dates, start first (or both blank for the season in Settings)"))
			continue
		}
		start, target = ts.Format("01-02-2006"), tt.Format("01-02-2006")
		k := seasonKey(start, target) + "|" + day.Format(dayLayout)
		d := days[k]
		if d == nil {
			d = &importDay{file: name, start: start, target: target, at: day.Format(dayLayout) + " 00:00",
				snap: Snapshot{Date: day.Format(dayLayout), Source: sourceManual}}
			days[k] = d
			order = append(order, k)
		}
		hm := HistoryMetric{Key: key, Name: mname, Unit: unit, Remaining: rem, Total: total, Pct: pctFromRemaining(key, rem, total)}
		replaced := false
		for i := range d.snap.Metrics {
			if d.snap.Metrics[i].Key == key { // a later row for the same day and metric wins
				d.snap.Metrics[i], replaced = hm, true
			}
		}
		if !replaced {
			d.snap.Metrics = append(d.snap.Metrics, hm)
		}
	}
	var out []importDay
	for _, k := range order {
		d := days[k]
		sort.SliceStable(d.snap.Metrics, func(i, j int) bool { return metricOrder(d.snap.Metrics[i].Key) < metricOrder(d.snap.Metrics[j].Key) })
		out = append(out, *d)
	}
	if len(out) == 0 && len(errs) == 0 {
		errs = append(errs, ImportResult{File: name, Outcome: "error", Detail: "no filled-in rows"})
	}
	return out, errs
}

func metricOrder(key string) int {
	for i, m := range burnMetrics {
		if m.Key == key {
			return i
		}
	}
	return len(burnMetrics)
}

// ManualTemplate is a CSV to fill in by hand: the columns, and one row per
// metric for the season in Settings.
func ManualTemplate(start, target string) []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write(csvColumns)
	for _, m := range burnMetrics {
		_ = w.Write([]string{"", m.Name, "", "", "", "", start, target})
	}
	w.Flush()
	return b.Bytes()
}

// Import adds the days read from files. A day saved by a review run here is
// never replaced; an imported one is. Within one import the latest result for
// a date wins.
func (h *HistoryStore) Import(days []importDay) ([]ImportResult, error) {
	sort.SliceStable(days, func(i, j int) bool { return days[i].at < days[j].at })
	latest := map[string]int{}
	for i, d := range days {
		latest[seasonKey(d.start, d.target)+"|"+d.snap.Date] = i
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var res []ImportResult
	var keep []importDay
	for i, d := range days {
		r := ImportResult{File: d.file, Date: usDate(d.snap.Date), Season: seasonKey(d.start, d.target)}
		var old *Snapshot
		for _, s := range h.seasons[seasonKey(d.start, d.target)].Days {
			if s.Date == d.snap.Date {
				s := s
				old = &s
			}
		}
		switch {
		case latest[seasonKey(d.start, d.target)+"|"+d.snap.Date] != i:
			r.Outcome, r.Detail = "skipped", "a later result for the same day in this import is used"
		case old != nil && old.fromRun():
			r.Outcome, r.Detail = "skipped", "that day was saved by a review run in this app, which is kept"
		case old != nil:
			r.Outcome, r.Detail = "replaced", "replaces the day imported earlier"
		default:
			r.Outcome = "imported"
		}
		if r.Outcome != "skipped" {
			keep = append(keep, d)
			noun := "metrics"
			if len(d.snap.Metrics) == 1 {
				noun = "metric"
			}
			r.Detail = strings.TrimSpace(fmt.Sprintf("%d %s %s", len(d.snap.Metrics), noun, r.Detail))
		}
		res = append(res, r)
	}
	if len(keep) == 0 {
		return res, nil
	}
	now := time.Now().Format(time.RFC3339)
	err := h.write(func(next map[string]SeasonHistory) {
		for _, d := range keep {
			d.snap.SavedAt = now
			putDay(next, d.start, d.target, d.snap)
		}
	})
	return res, err
}

// importFiles reads each uploaded file by its extension and imports the days.
func (h *HistoryStore) importFiles(files map[string][]byte, names []string, defStart, defTarget string) ([]ImportResult, error) {
	var days []importDay
	var errs []ImportResult
	for _, n := range names {
		lower := strings.ToLower(n)
		switch {
		case strings.HasSuffix(lower, ".xlsx"):
			d, err := parseReportXLSX(n, files[n])
			if err != nil {
				errs = append(errs, ImportResult{File: n, Outcome: "error", Detail: err.Error()})
				continue
			}
			days = append(days, d)
		case strings.HasSuffix(lower, ".csv"):
			d, e := parseManualCSV(n, files[n], defStart, defTarget)
			days, errs = append(days, d...), append(errs, e...)
		default:
			errs = append(errs, ImportResult{File: n, Outcome: "error", Detail: "only .xlsx readiness reports and .csv files can be imported"})
		}
	}
	res, err := h.Import(days)
	return append(res, errs...), err
}

// readAllLimited reads at most max bytes.
func readAllLimited(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err == nil && int64(len(b)) > max {
		err = fmt.Errorf("larger than %d MB", max>>20)
	}
	return b, err
}
