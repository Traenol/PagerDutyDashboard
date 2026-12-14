package main

// Readiness history for the burndown charts: one snapshot per day per season
// (season start and target date). A later save on the same day replaces that
// day's snapshot; earlier days are never changed.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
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
	// Projected continues the recent trend from the latest saved day.
	Projected []*float64 `json:"projected,omitempty"`
	// Outlook says whether that trend meets the deadline: green (done or on
	// track), amber (late, but within the season), red, or na.
	Outlook     string `json:"outlook"`
	OutlookText string `json:"outlook_text"`
}

type Burndown struct {
	SeasonStart string       `json:"season_start"`
	TargetDate  string       `json:"target_date"`
	Deadline    string       `json:"deadline"` // YYYY-MM-DD: the ideal line reaches zero here
	End         string       `json:"end"`      // YYYY-MM-DD: the target date
	Latest      string       `json:"latest"`   // last saved day
	Dates       []string     `json:"dates"`    // YYYY-MM-DD
	Sources     []string     `json:"sources"`  // per date: run, report, manual, or "" (no data)
	HasIdeal    bool         `json:"has_ideal"`
	Note        string       `json:"note"`
	Metrics     []BurnSeries `json:"metrics"`
}

func fptr(v float64) *float64 { return &v }

// trendDays is how far back the projection looks.
const trendDays = 21

func dayAt(v string) time.Time {
	t, _ := time.Parse(dayLayout, v)
	return t
}

// BuildBurndown turns a season's snapshots into chart series over the whole
// season: one date per calendar day from the season start (or the first saved
// day, if earlier) to the target date. The ideal line runs from the first day's
// remaining work to zero on the deadline: the season start, or the target date
// when history only begins after the season start.
func BuildBurndown(s SeasonHistory) *Burndown {
	b := &Burndown{SeasonStart: s.SeasonStart, TargetDate: s.TargetDate, Dates: []string{}, Sources: []string{}, Metrics: []BurnSeries{}}
	start, startErr := time.Parse("01-02-2006", s.SeasonStart)
	end, endErr := time.Parse("01-02-2006", s.TargetDate)
	if len(s.Days) == 0 {
		if startErr == nil {
			b.Deadline = start.Format(dayLayout)
		}
		b.Note = "No history saved for this season yet: each run of the review saves the day's results."
		return b
	}
	first, latest := s.Days[0].Date, s.Days[len(s.Days)-1].Date
	from, to := dayAt(first), dayAt(latest)
	if startErr == nil && start.Before(from) {
		from = start
	}
	if endErr == nil {
		b.End = end.Format(dayLayout)
		if end.After(to) {
			to = end
		}
	}
	b.Latest = latest
	saved := map[string]string{}
	for _, d := range s.Days {
		saved[d.Date] = d.Source
		if d.fromRun() {
			saved[d.Date] = sourceRun
		}
	}
	idx := map[string]int{}
	for t := from; !t.After(to) && len(b.Dates) < 1100; t = t.AddDate(0, 0, 1) {
		d := t.Format(dayLayout)
		idx[d] = len(b.Dates)
		b.Dates, b.Sources = append(b.Dates, d), append(b.Sources, saved[d])
	}

	var deadline time.Time
	switch {
	case startErr == nil && first < start.Format(dayLayout):
		deadline = start
	case endErr == nil && first < end.Format(dayLayout):
		deadline = end
		if startErr == nil {
			b.Note = fmt.Sprintf("History starts on %s, on or after the season start (%s), so the goal shown is the target date, %s.",
				usDate(first), s.SeasonStart, s.TargetDate)
		}
	}
	if !deadline.IsZero() {
		b.Deadline, b.HasIdeal = deadline.Format(dayLayout), true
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
	for _, om := range order {
		bs := BurnSeries{Key: om.Key, Name: om.Name, Unit: om.Unit,
			Remaining: make([]*float64, len(b.Dates)), Total: make([]*float64, len(b.Dates))}
		var points []burnPoint
		for _, d := range s.Days {
			for _, m := range d.Metrics {
				i, ok := idx[d.Date]
				if m.Key == om.Key && ok {
					bs.Remaining[i], bs.Total[i] = fptr(m.Remaining), fptr(m.Total)
					points = append(points, burnPoint{dayAt(d.Date), m.Remaining})
				}
			}
		}
		if b.HasIdeal && len(points) > 0 {
			bs.Ideal = make([]*float64, len(b.Dates))
			first := points[0]
			whole := deadline.Sub(first.at).Hours()
			for i, d := range b.Dates {
				t := dayAt(d)
				if t.Before(first.at) {
					continue
				}
				v := 0.0
				if left := deadline.Sub(t).Hours(); left > 0 && whole > 0 {
					v = round1(first.left * left / whole)
				}
				bs.Ideal[i] = fptr(v)
			}
		}
		project(&bs, b, idx, points)
		b.Metrics = append(b.Metrics, bs)
	}
	return b
}

type burnPoint struct {
	at   time.Time
	left float64
}

// slope is the least-squares change in remaining work per day over the recent
// points (at least the last two).
func slope(points []burnPoint) float64 {
	last := points[len(points)-1].at
	i := 0
	for i < len(points)-2 && points[i].at.Before(last.AddDate(0, 0, -trendDays)) {
		i++
	}
	var n, sx, sy, sxx, sxy float64
	for _, p := range points[i:] {
		x := p.at.Sub(last).Hours() / 24
		n, sx, sy, sxx, sxy = n+1, sx+x, sy+p.left, sxx+x*x, sxy+x*p.left
	}
	if d := n*sxx - sx*sx; d != 0 {
		return (n*sxy - sx*sy) / d
	}
	return 0
}

// project adds the trend line and the on-track verdict to bs.
func project(bs *BurnSeries, b *Burndown, idx map[string]int, points []burnPoint) {
	if len(points) == 0 {
		bs.Outlook, bs.OutlookText = "na", "No data."
		return
	}
	last := points[len(points)-1]
	amount := func(v float64) string { return fmt.Sprintf("%g %s", round1(v), bs.Unit) }
	if last.left <= 0 {
		bs.Outlook, bs.OutlookText = "green", "Complete: nothing remaining."
		return
	}
	if len(points) < 2 {
		bs.Outlook, bs.OutlookText = "na", "Not enough history for a trend: it needs two saved days."
		return
	}
	rate := slope(points)
	at := func(t time.Time) float64 { return math.Max(0, last.left+rate*t.Sub(last.at).Hours()/24) }
	if i, ok := idx[last.at.Format(dayLayout)]; ok {
		bs.Projected = make([]*float64, len(b.Dates))
		for ; i < len(b.Dates); i++ {
			v := round1(at(dayAt(b.Dates[i])))
			bs.Projected[i] = fptr(v)
			if v == 0 {
				break
			}
		}
	}
	deadline, end := dayAt(b.Deadline), dayAt(b.End)
	var done time.Time // when the trend reaches zero; zero if it never does
	if rate < -1e-9 {
		if days := math.Ceil(last.left/-rate - 1e-9); days < 3660 {
			done = last.at.AddDate(0, 0, int(days))
		}
	}
	finish := func() string { return usDate(done.Format(dayLayout)) }
	past := b.Deadline == "" || !last.at.Before(deadline)
	switch {
	case done.IsZero():
		bs.Outlook, bs.OutlookText = "red", "Behind: the recent trend is not going down; "+amount(last.left)+" remaining."
	case !past && !done.After(deadline):
		bs.Outlook, bs.OutlookText = "green", fmt.Sprintf("On track: projected to finish %s, by the deadline of %s.", finish(), usDate(b.Deadline))
	case b.End != "" && !done.After(end):
		bs.Outlook = "amber"
		if past {
			bs.OutlookText = fmt.Sprintf("Past the deadline with %s left: projected to finish %s, before the target date.", amount(last.left), finish())
		} else {
			bs.OutlookText = fmt.Sprintf("Behind: about %s will remain on %s; projected to finish %s.", amount(at(deadline)), usDate(b.Deadline), finish())
		}
	default:
		bs.Outlook = "red"
		left := ""
		if b.End != "" {
			left = fmt.Sprintf(", with about %s left on the target date", amount(at(end)))
		}
		bs.OutlookText = fmt.Sprintf("Behind: not projected to finish this season%s.", left)
	}
}

// usDate shows YYYY-MM-DD as MM-DD-YYYY, the format used everywhere else.
func usDate(d string) string {
	if t, err := time.Parse(dayLayout, d); err == nil {
		return t.Format("01-02-2006")
	}
	return d
}
