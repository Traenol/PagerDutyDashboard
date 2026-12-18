package main

// Drill state and audit log, persisted as JSON under drill_data/.
// The API key is never part of anything written here.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	StatusPlanning = "planning"
	StatusAwaiting = "awaiting approval"
	StatusApproved = "approved"
	StatusEnded    = "ended"

	PhasePending   = "pending"
	PhaseCreating  = "creating"
	PhaseWaiting   = "waiting"
	PhaseReviewing = "reviewing"
	PhaseDone      = "done"
	PhaseCancelled = "cancelled"

	EndReview = "review"
	EndCancel = "cancel"
)

const (
	reasonNoOncalls = "no on-call users"
	reasonConflict  = "conflict at run time"
)

type DrillConfig struct {
	TeamIDs      []string `json:"team_ids"`
	TeamNames    []string `json:"team_names"`
	NameTemplate string   `json:"name_template"`
	RunLabel     string   `json:"run_label"`
	FromEmail    string   `json:"from_email"`
	RedBelow     float64  `json:"red_below"` // report colours, from Settings
	AmberBelow   float64  `json:"amber_below"`
	// Schedule, when set, plans phases into time slots.
	Schedule *Schedule `json:"schedule,omitempty"`
	// PhaseCount, when set, is exactly how many phases to use, spread evenly;
	// PhaseSize caps the policies per phase (0 means the default).
	PhaseCount int `json:"phase_count,omitempty"`
	PhaseSize  int `json:"phase_size,omitempty"`
	// ImportedFrom is the drill of the plan file this one was made from. Such a
	// drill never gains policies: it can be re-planned but not regenerated.
	ImportedFrom string `json:"imported_from,omitempty"`
}

const (
	maxPhaseSize = 100
	maxPhases    = 200
)

func (c *DrillConfig) size(def int) int {
	if c.PhaseSize > 0 {
		return c.PhaseSize
	}
	return def
}

type UserRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type PlanEP struct {
	EPID        string    `json:"ep_id"`
	Name        string    `json:"name"`
	URL         string    `json:"url"`
	TeamID      string    `json:"team_id"`
	TeamName    string    `json:"team_name"`
	ServiceName string    `json:"service_name"`
	Users       []UserRef `json:"users"`
	Primary     []UserRef `json:"primary,omitempty"` // level 1 on-calls
	// Members is everyone on the policy, on call or not; nil in older plans.
	Members []EPMember `json:"members"`
	// Services are the real services using the policy; nil in older plans.
	Services []Ref `json:"services"`
	// Path is the policy's escalation rules; nil in older plans.
	Path *EPPath `json:"path,omitempty"`
	// OverlapAccepted: the operator accepted this policy sharing people with
	// another policy of its phase.
	OverlapAccepted bool   `json:"overlap_accepted,omitempty"`
	Phase           int    `json:"phase"` // 1-based; 0 when failed
	FailReason      string `json:"fail_reason,omitempty"`
}

type Plan struct {
	Seed      uint64    `json:"seed,string"` // string: exceeds JavaScript's integer range
	CreatedAt time.Time `json:"created_at"`
	EPs       []*PlanEP `json:"eps"`
	Notes     []string  `json:"notes"`              // why phases are under the size limit
	Coverage  string    `json:"coverage,omitempty"` // scheduled drills: responders reached
	// Changes: what differs in PagerDuty from the imported plan file
	Changes    []string   `json:"changes,omitempty"`
	Overlaps   []Overlap  `json:"overlaps,omitempty"` // unrun phases only
	ApprovedAt *time.Time `json:"approved_at,omitempty"`
}

type Gathered struct {
	At         time.Time         `json:"at"`
	Incident   json.RawMessage   `json:"incident"`
	LogEntries []json.RawMessage `json:"log_entries"`
	// Users maps the ID of each user with a failed notification to their email
	// (blank if PagerDuty has no such user). A key that is present is not fetched again.
	Users map[string]string `json:"users,omitempty"`
}

type Item struct {
	EPID           string     `json:"ep_id"`
	EPName         string     `json:"ep_name"`
	TeamID         string     `json:"team_id"`
	TeamName       string     `json:"team_name"`
	ServiceName    string     `json:"service_name"`
	ServiceIntent  bool       `json:"service_intent"` // a create call may have been made
	ServiceID      string     `json:"service_id"`
	ServiceURL     string     `json:"service_url"`
	IncidentIntent bool       `json:"incident_intent"`
	IncidentID     string     `json:"incident_id"`
	IncidentURL    string     `json:"incident_url"`
	IncidentStatus string     `json:"incident_status"`
	FiredAt        *time.Time `json:"fired_at,omitempty"`
	CreateError    string     `json:"create_error,omitempty"`
	GatherDone     bool       `json:"gather_done"`
	Gathered       *Gathered  `json:"gathered,omitempty"`
	GatherError    string     `json:"gather_error,omitempty"`
	ResolveIntent  bool       `json:"resolve_intent"`
	ResolveDone    bool       `json:"resolve_done"`
	ResolvedByApp  bool       `json:"resolved_by_app"`
	ResolveError   string     `json:"resolve_error,omitempty"`
	ServiceDeleted bool       `json:"service_deleted"`
	CleanupError   string     `json:"cleanup_error,omitempty"`
}

type Phase struct {
	Number int      `json:"number"`
	Status string   `json:"status"`
	EPIDs  []string `json:"ep_ids"`
	// scheduled drills: the phase may be started from PlannedStart until StartBy
	PlannedStart *time.Time `json:"planned_start,omitempty"`
	StartBy      *time.Time `json:"start_by,omitempty"`
	LateStart    bool       `json:"late_start,omitempty"` // started after StartBy by operator override
	EarlyStart   bool       `json:"early_start,omitempty"` // started before PlannedStart by operator override
	// Overlaps accepted in the plan, kept for this phase once it starts
	Overlaps    []Overlap  `json:"overlaps,omitempty"`
	Items       []*Item    `json:"items"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	ReviewDueAt *time.Time `json:"review_due_at,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	ReviewNow   bool       `json:"review_now,omitempty"` // do not wait for the clock
	Gathered    bool       `json:"gathered"`
	Reported    bool       `json:"reported"`
	Resolved    bool       `json:"resolved"`
	Cleaned     bool       `json:"cleaned"`
}

func (p *Phase) running() bool {
	return p.Status == PhaseCreating || p.Status == PhaseWaiting || p.Status == PhaseReviewing
}

type Drill struct {
	ID        string       `json:"id"`
	CreatedAt time.Time    `json:"created_at"`
	Status    string       `json:"status"`
	Config    DrillConfig  `json:"config"`
	Plan      Plan         `json:"plan"`
	Phases    []*Phase     `json:"phases"`
	Report    *DrillReport `json:"report,omitempty"`
	// Simulation is set on a mock drill: invented responses, never saved.
	Simulation *Simulation `json:"simulation,omitempty"`
	Ending     string      `json:"ending,omitempty"` // end requested: "review" or "cancel"
	EndedAt    *time.Time  `json:"ended_at,omitempty"`
	EndNote    string      `json:"end_note,omitempty"`
	Error      string      `json:"error,omitempty"` // last engine error, shown to the user
}

func (d *Drill) planEP(id string) *PlanEP {
	for _, e := range d.Plan.EPs {
		if e.EPID == id {
			return e
		}
	}
	return nil
}

func (d *Drill) runningPhase() *Phase {
	for _, p := range d.Phases {
		if p.running() {
			return p
		}
	}
	return nil
}

func (d *Drill) nextPhase() *Phase {
	for _, p := range d.Phases {
		if p.Status == PhasePending {
			return p
		}
	}
	return nil
}

type AuditEntry struct {
	Time   time.Time `json:"time"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Drill  string    `json:"drill,omitempty"`
	Phase  int       `json:"phase,omitempty"`
	Target string    `json:"target,omitempty"`
	Result string    `json:"result"`
	Detail string    `json:"detail,omitempty"`
}

type DrillStore struct {
	dir string
	mu  sync.Mutex // audit file
}

func NewDrillStore(dir string) (*DrillStore, error) {
	if err := os.MkdirAll(filepath.Join(dir, "drills"), 0o700); err != nil {
		return nil, err
	}
	return &DrillStore{dir: dir}, nil
}

// writeFileAtomic replaces path so that a crash leaves the old or the new file.
func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	// Windows: a scanner may briefly hold the target open.
	for i := 0; ; i++ {
		if err = os.Rename(tmp, path); err == nil || i == 20 {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *DrillStore) Save(d *Drill) error {
	b, err := json.MarshalIndent(d, "", " ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.dir, "drills", d.ID+".json"), b)
}

// LoadAll returns every stored drill, oldest first. An unreadable file is an
// error: silently skipping it could leave temporary services behind.
func (s *DrillStore) LoadAll() ([]*Drill, error) {
	names, err := filepath.Glob(filepath.Join(s.dir, "drills", "*.json"))
	if err != nil {
		return nil, err
	}
	var out []*Drill
	for _, n := range names {
		b, err := os.ReadFile(n)
		if err != nil {
			return nil, err
		}
		d := &Drill{}
		if err := json.Unmarshal(b, d); err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *DrillStore) Audit(e AuditEntry) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if e.Result != "ok" {
		log.Printf("drill audit: %s %s %s: %s", e.Action, e.Target, e.Result, e.Detail)
	}
	b, _ := json.Marshal(e)
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(s.dir, "audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("cannot write audit log: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		log.Printf("cannot write audit log: %v", err)
	}
}

func (s *DrillStore) AuditEntries() ([]AuditEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(filepath.Join(s.dir, "audit.jsonl"))
	if os.IsNotExist(err) {
		return []AuditEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := []AuditEntry{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var e AuditEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			e = AuditEntry{Action: "unreadable audit line", Result: "error", Detail: sc.Text()}
		}
		out = append(out, e)
	}
	return out, sc.Err()
}
