package main

// Readiness history for the burndown charts: one snapshot per day per season
// (season start and target date). A later save on the same day replaces that
// day's snapshot; earlier days are never changed.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"sync"
	"time"
)

const dayLayout = "2006-01-02"

type HistoryMetric struct {
	Key       string  `json:"key"`
	Name      string  `json:"name"`
	Unit      string  `json:"unit"`
	Remaining float64 `json:"remaining"` // work left: total minus done
	Total     float64 `json:"total"`
	Pct       float64 `json:"pct"`
	Status    string  `json:"status"`
}

type Snapshot struct {
	Date    string `json:"date"` // YYYY-MM-DD in the report's time zone
	SavedAt string `json:"saved_at"`
	// Source: "run" (or empty, from before imports) for a review run here;
	// "report" for an imported Excel report; "manual" for a CSV row
	Source  string          `json:"source,omitempty"`
	Metrics []HistoryMetric `json:"metrics"`
}

type SeasonHistory struct {
	SeasonStart string     `json:"season_start"` // MM-DD-YYYY
	TargetDate  string     `json:"target_date"`  // MM-DD-YYYY
	Days        []Snapshot `json:"days"`         // oldest first
}

type HistoryStore struct {
	mu      sync.Mutex
	path    string
	seasons map[string]SeasonHistory
}

func seasonKey(start, target string) string { return start + " to " + target }

// NewHistoryStore refuses an unreadable file rather than overwriting it.
func NewHistoryStore(path string) (*HistoryStore, error) {
	h := &HistoryStore{path: path, seasons: map[string]SeasonHistory{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &h.seasons); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if h.seasons == nil {
		h.seasons = map[string]SeasonHistory{}
	}
	return h, nil
}

// remaining is the work left on a metric. For the informational Services
// metric the numerator already counts the services needing attention.
func remaining(m Metric) float64 {
	if m.Info {
		return m.Num
	}
	return round1(m.Den - m.Num)
}

// burnUnit names what a metric's remaining work counts.
func burnUnit(m Metric) string {
	if m.Key == "team" {
		return "teams"
	}
	return m.Unit
}

// Save records r (with review decisions applied) as the snapshot of the day
// it was run.
func (h *HistoryStore) Save(r *Report) error {
	if r == nil || r.Day == "" || r.SeasonStart == "" || r.TargetDate == "" {
		return errors.New("report has no date or season")
	}
	snap := Snapshot{Date: r.Day, SavedAt: time.Now().Format(time.RFC3339), Source: sourceRun}
	for _, m := range r.Metrics {
		snap.Metrics = append(snap.Metrics, HistoryMetric{m.Key, m.Name, burnUnit(m), remaining(m), m.Den, m.Pct, m.Status})
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.write(func(next map[string]SeasonHistory) { putDay(next, r.SeasonStart, r.TargetDate, snap) })
}

const (
	sourceRun    = "run"
	sourceReport = "report"
	sourceManual = "manual"
)

// fromRun tells whether a saved day came from a review run in this app.
func (s Snapshot) fromRun() bool { return s.Source == "" || s.Source == sourceRun }

// write applies change to a copy of the seasons and saves it; the copy only
// replaces the seasons in memory once the file is written. Hold h.mu.
func (h *HistoryStore) write(change func(next map[string]SeasonHistory)) error {
	next := make(map[string]SeasonHistory, len(h.seasons)+1)
	for k, v := range h.seasons {
		next[k] = v
	}
	change(next)
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(h.path, b); err != nil {
		return err
	}
	h.seasons = next
	return nil
}

// putDay sets the snapshot of snap.Date, replacing any there.
func putDay(m map[string]SeasonHistory, start, target string, snap Snapshot) {
	key := seasonKey(start, target)
	s := m[key]
	s.SeasonStart, s.TargetDate = start, target
	days := []Snapshot{}
	for _, d := range s.Days {
		if d.Date != snap.Date {
			days = append(days, d)
		}
	}
	days = append(days, snap)
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	s.Days = days
	m[key] = s
}

// Season returns the saved days of one season.
func (h *HistoryStore) Season(start, target string) SeasonHistory {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.seasons[seasonKey(start, target)]
	s.SeasonStart, s.TargetDate = start, target
	s.Days = append([]Snapshot(nil), s.Days...)
	return s
}

// BurnSeries holds one metric's lines, lined up with Burndown.Dates; a nil
// value is a day without data.
type BurnSeries struct {
	Key       string     `json:"key"`
	Name      string     `json:"name"`
	Unit      string     `json:"unit"`
	Remaining []*float64 `json:"remaining"`
	Total     []*float64 `json:"total"`
	Ideal     []*float64 `json:"ideal,omitempty"`
}

type Burndown struct {
	SeasonStart string       `json:"season_start"`
	TargetDate  string       `json:"target_date"`
	Deadline    string       `json:"deadline"` // YYYY-MM-DD: the ideal line reaches zero here
	Dates       []string     `json:"dates"`    // YYYY-MM-DD
	Sources     []string     `json:"sources"`  // per date: run, report, manual, or "" (no data)
	HasIdeal    bool         `json:"has_ideal"`
	Note        string       `json:"note"`
	Metrics     []BurnSeries `json:"metrics"`
}

func fptr(v float64) *float64 { return &v }

// BuildBurndown turns a season's snapshots into chart series. The ideal line
// runs from the first day's remaining work to zero on the season start, and is
// only drawn when history begins before the season start.
func BuildBurndown(s SeasonHistory) *Burndown {
	b := &Burndown{SeasonStart: s.SeasonStart, TargetDate: s.TargetDate, Dates: []string{}, Sources: []string{}, Metrics: []BurnSeries{}}
	deadline, err := time.Parse("01-02-2006", s.SeasonStart)
	if err == nil {
		b.Deadline = deadline.Format(dayLayout)
	}
	if len(s.Days) == 0 {
		b.Note = "No history saved for this season yet: each run of the review saves the day's results."
		return b
	}
	for _, d := range s.Days {
		src := d.Source
		if d.fromRun() {
			src = sourceRun
		}
		b.Dates, b.Sources = append(b.Dates, d.Date), append(b.Sources, src)
	}
	first := s.Days[0].Date
	b.HasIdeal = b.Deadline != "" && first < b.Deadline
	if b.HasIdeal && s.Days[len(s.Days)-1].Date < b.Deadline {
		b.Dates, b.Sources = append(b.Dates, b.Deadline), append(b.Sources, "") // the ideal line ends here
	}
	if !b.HasIdeal && b.Deadline != "" {
		b.Note = fmt.Sprintf("History starts on %s, on or after the season start (%s), so there is no ideal line: only the actual trend is shown.",
			usDate(first), s.SeasonStart)
	}
	// metrics in the order of the latest day, then any older ones
	var order []HistoryMetric
	seen := map[string]bool{}
	for i := len(s.Days) - 1; i >= 0; i-- {
		for _, m := range s.Days[i].Metrics {
			if _, _, _, known := findBurnMetric(m.Key); known && !seen[m.Key] { // Services, saved before it was dropped, is left out
				seen[m.Key] = true
				order = append(order, m)
			}
		}
	}
	idx := map[string]int{}
	for i, d := range b.Dates {
		idx[d] = i
	}
	t0, _ := time.Parse(dayLayout, first)
	span := deadline.Sub(t0).Hours() / 24
	for _, om := range order {
		bs := BurnSeries{Key: om.Key, Name: om.Name, Unit: om.Unit,
			Remaining: make([]*float64, len(b.Dates)), Total: make([]*float64, len(b.Dates))}
		var start *float64
		for _, d := range s.Days {
			for _, m := range d.Metrics {
				if m.Key == om.Key {
					bs.Remaining[idx[d.Date]], bs.Total[idx[d.Date]] = fptr(m.Remaining), fptr(m.Total)
					if start == nil {
						start = fptr(m.Remaining)
					}
				}
			}
		}
		if b.HasIdeal && start != nil {
			bs.Ideal = make([]*float64, len(b.Dates))
			for i, d := range b.Dates {
				t, _ := time.Parse(dayLayout, d)
				left := deadline.Sub(t).Hours() / 24
				v := 0.0
				if left > 0 && span > 0 {
					v = round1(*start * left / span)
				}
				bs.Ideal[i] = fptr(v)
			}
		}
		b.Metrics = append(b.Metrics, bs)
	}
	return b
}

// usDate shows YYYY-MM-DD as MM-DD-YYYY, the format used everywhere else.
func usDate(d string) string {
	if t, err := time.Parse(dayLayout, d); err == nil {
		return t.Format("01-02-2006")
	}
	return d
}
