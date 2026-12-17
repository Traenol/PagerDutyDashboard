package main

// The Health trend: one snapshot per day, kept for a rolling 90 days.

import (
	"encoding/json"
	"os"
	"sort"
	"sync"
	"time"
)

const healthTrendDays = 90

type healthPoint struct {
	Total   int `json:"total"`
	Failing int `json:"failing"`
}

type healthDay struct {
	Date   string                 `json:"date"` // YYYY-MM-DD, in the Settings time zone
	At     time.Time              `json:"at"`
	Score  *float64               `json:"score"`
	Status string                 `json:"status"`
	Checks map[string]healthPoint `json:"checks"`
}

// TrendPoint is one day on the trend chart.
type TrendPoint struct {
	Date   string   `json:"date"`
	Score  *float64 `json:"score"`
	Status string   `json:"status"`
}

type HealthTrend struct {
	Days   int          `json:"days"`
	Points []TrendPoint `json:"points"`
	// Change is the score now less the score at the start of the window.
	Change *float64 `json:"change,omitempty"`
}

type HealthHistory struct {
	mu   sync.Mutex
	path string
	days []healthDay
}

func NewHealthHistory(path string) (*HealthHistory, error) {
	h := &HealthHistory{path: path}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &h.days); err != nil {
		return nil, err
	}
	return h, nil
}

func dayKey(t time.Time, loc *time.Location) string { return t.In(loc).Format("2006-01-02") }

// Save records the report as the snapshot of its day (a later run the same day
// replaces the earlier one) and forgets days older than the trend window.
func (h *HealthHistory) Save(r *HealthReport, loc *time.Location) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := healthDay{Date: dayKey(r.GeneratedAt, loc), At: r.GeneratedAt, Score: r.Score, Status: r.Overall, Checks: map[string]healthPoint{}}
	for _, c := range r.Checks {
		if c.Pct != nil {
			d.Checks[c.ID] = healthPoint{c.Total, c.Failing}
		}
	}
	next := []healthDay{}
	cut := dayKey(r.GeneratedAt.AddDate(0, 0, -healthTrendDays), loc)
	for _, x := range h.days {
		if x.Date != d.Date && x.Date > cut {
			next = append(next, x)
		}
	}
	next = append(next, d)
	sort.Slice(next, func(i, j int) bool { return next[i].Date < next[j].Date })
	b, _ := json.MarshalIndent(next, "", " ")
	if err := os.WriteFile(h.path, b, 0o600); err != nil {
		return err
	}
	h.days = next
	return nil
}

// Previous returns the failing count of every check on the latest day before
// date, or nil if there is none.
func (h *HealthHistory) Previous(date string) map[string]healthPoint {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.days) - 1; i >= 0; i-- {
		if h.days[i].Date < date {
			return h.days[i].Checks
		}
	}
	return nil
}

// Trend is the score of each day of the last 90 days that has a snapshot.
func (h *HealthHistory) Trend(now time.Time, loc *time.Location) HealthTrend {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := HealthTrend{Days: healthTrendDays, Points: []TrendPoint{}}
	cut := dayKey(now.AddDate(0, 0, -healthTrendDays), loc)
	for _, d := range h.days {
		if d.Date > cut {
			t.Points = append(t.Points, TrendPoint{d.Date, d.Score, d.Status})
		}
	}
	if n := len(t.Points); n > 1 && t.Points[0].Score != nil && t.Points[n-1].Score != nil {
		c := round1(*t.Points[n-1].Score - *t.Points[0].Score)
		t.Change = &c
	}
	return t
}

// withDeltas fills in the change in failing items since the previous day.
func (r *HealthReport) withDeltas(prev map[string]healthPoint) {
	for i := range r.Checks {
		c := &r.Checks[i]
		if p, ok := prev[c.ID]; ok && c.Pct != nil {
			d := c.Failing - p.Failing
			c.Delta = &d
		}
	}
}
