package main

// Manual review decisions for Schedule Completeness (per policy) and Holiday
// Coverage (per policy and window). A row marked exempt is scored as 100%
// covered; rows without a decision stay "Pending", so newly created ones still
// show up for review.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"
)

const (
	reviewPending   = "pending"
	reviewExempt    = "exempt"
	reviewNonExempt = "non_exempt"
)

var reviewLabel = map[string]string{reviewPending: "Pending", reviewExempt: "Exempt", reviewNonExempt: "Non-Exempt"}

// ReviewRow describes the matching row of a reviewable table.
type ReviewRow struct {
	ID     string `json:"id"` // decision key: policy ID, or holiday:<policy ID>:<window>
	Status string `json:"status"`
	Note   string `json:"note"`

	policy    string
	schedules []string // level-1 v3 schedule IDs on the policy now
	missing   float64  // service-weighted hours not covered
}

type Decision struct {
	Status    string   `json:"status"` // exempt | non_exempt
	Policy    string   `json:"policy"` // name, for people reading the file
	Schedules []string `json:"schedules"`
	UpdatedAt string   `json:"updated_at"`
	UpdatedBy string   `json:"updated_by"`
}

// ReviewStore keeps decisions by ReviewRow ID in a JSON file.
type ReviewStore struct {
	mu   sync.Mutex
	path string
	d    map[string]Decision
}

// NewReviewStore refuses an unreadable file rather than silently losing the
// decisions in it on the next save.
func NewReviewStore(path string) (*ReviewStore, error) {
	st := &ReviewStore{path: path, d: map[string]Decision{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &st.d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if st.d == nil {
		st.d = map[string]Decision{}
	}
	return st, nil
}

// Set records a decision for a row; "pending" removes it.
func (st *ReviewStore) Set(row ReviewRow, status, by string) error {
	if reviewLabel[status] == "" {
		return fmt.Errorf("unknown review status %q", status)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	next := make(map[string]Decision, len(st.d)+1)
	for k, v := range st.d {
		next[k] = v
	}
	if status == reviewPending {
		delete(next, row.ID)
	} else {
		next[row.ID] = Decision{status, row.policy, row.schedules, time.Now().Format(time.RFC3339), by}
	}
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(st.path, b); err != nil {
		return err
	}
	st.d = next
	return nil
}

// status is the decision that applies to row. A decision lapses when the policy
// has gained a level-1 schedule that was not there when it was reviewed.
func (st *ReviewStore) status(row ReviewRow) (status, note string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	d, ok := st.d[row.ID]
	if !ok {
		return reviewPending, ""
	}
	seen := toSet(d.Schedules)
	for _, id := range row.schedules {
		if !seen[id] {
			return reviewPending, "New schedule added since it was marked " + reviewLabel[d.Status] + ": review again"
		}
	}
	return d.Status, ""
}

// Apply returns a copy of r with the current decisions filled in and exempt
// rows counted as fully covered. r itself is not changed.
func (st *ReviewStore) Apply(r *Report) *Report {
	if r == nil {
		return nil
	}
	out := *r
	out.Metrics = append([]Metric(nil), r.Metrics...)
	for i := range out.Metrics {
		m := &out.Metrics[i]
		if m.Reviews == nil {
			continue
		}
		rows := append([]ReviewRow(nil), m.Reviews...)
		num, exempt := m.rawNum, 0
		for j := range rows {
			rows[j].Status, rows[j].Note = st.status(rows[j])
			if rows[j].Status == reviewExempt {
				num += rows[j].missing
				exempt++
			}
		}
		m.Reviews = rows
		if exempt == 0 {
			continue
		}
		m.Num = round1(num)
		m.Pct = round1(pctOf(num, m.rawDen))
		m.Status = statusOf(Settings{RedBelow: r.RedBelow, AmberBelow: r.AmberBelow}, pctOf(num, m.rawDen), m.rawDen)
		noun := "row"
		if exempt > 1 {
			noun = "rows"
		}
		m.Note += fmt.Sprintf(" · %d exempt %s counted as 100%%", exempt, noun)
	}
	return &out
}

// findReviewRow looks up a reviewable row of r by its ID.
func findReviewRow(r *Report, id string) (ReviewRow, bool) {
	if r != nil {
		for _, m := range r.Metrics {
			for _, row := range m.Reviews {
				if row.ID == id {
					return row, true
				}
			}
		}
	}
	return ReviewRow{}, false
}
