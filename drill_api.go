package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// view is a copy of what the pages show, taken under the engine lock.
func (e *Engine) view(id string, dry bool) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	type summary struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Created string `json:"created"`
		Note    string `json:"note"`
	}
	history := []summary{}
	for i := len(e.drills) - 1; i >= 0; i-- {
		d := e.drills[i]
		history = append(history, summary{d.ID, d.Status, stamp(&d.CreatedAt), d.EndNote})
	}
	var d *Drill
	switch {
	case dry:
		d = e.dryRun
	case id != "":
		d = e.findLocked(id)
	default:
		d = e.activeLocked()
		if d == nil && len(e.drills) > 0 {
			d = e.drills[len(e.drills)-1]
		}
	}
	var copyOf *Drill
	if d != nil {
		cp := *d
		// the page does not need the raw gathered data
		cp.Phases = nil
		for _, p := range d.Phases {
			pc := *p
			pc.Items = []*Item{}
			for _, it := range p.Items {
				ic := *it
				ic.Gathered = nil
				pc.Items = append(pc.Items, &ic)
			}
			cp.Phases = append(cp.Phases, &pc)
		}
		copyOf = &cp
	}
	active := e.activeLocked()
	activeID := ""
	if active != nil {
		activeID = active.ID
	}
	return json.Marshal(map[string]any{"drill": copyOf, "dry_run": dry, "active_id": activeID, "history": history, "phase_size": e.size, "now": e.now()})
}

func (e *Engine) findLocked(id string) *Drill {
	for _, d := range e.drills {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// export builds a workbook from the saved state, never from a half-written one.
func (e *Engine) export(id string, dry bool, build func(*Drill) ([]byte, error)) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.dryRun
	if !dry {
		d = e.findLocked(id)
	}
	if d == nil {
		return nil, fmt.Errorf("no such drill")
	}
	return build(d)
}

func sendXLSX(w http.ResponseWriter, name string, b []byte, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.xlsx"`, name, time.Now().Format("2006-01-02")))
	_, _ = w.Write(b)
}

func (e *Engine) register(mux *http.ServeMux) {
	reply := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, v)
	}
	ok := map[string]bool{"ok": true}
	post := func(path string, h func(w http.ResponseWriter, r *http.Request, body drillBody)) {
		mux.HandleFunc("/api/drill/"+path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "POST only", http.StatusMethodNotAllowed)
				return
			}
			var b drillBody
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			h(w, r, b)
		})
	}
	mux.HandleFunc("/api/drill/state", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		b, err := e.view(q.Get("id"), q.Get("dry") == "1")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/api/drill/teams", func(w http.ResponseWriter, r *http.Request) {
		t, err := e.Teams(r.Context())
		reply(w, t, err)
	})
	post("plan", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.CreatePlan(r.Context(), b.PlanRequest))
	})
	mux.HandleFunc("/api/drill/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
		f, _, err := r.FormFile("file")
		if err != nil {
			reply(w, nil, fmt.Errorf("could not read the upload (20 MB at most): %w", err))
			return
		}
		defer f.Close()
		reply(w, ok, e.ImportPlan(r.Context(), f, r.FormValue("from_email"), r.FormValue("simulate") == "1"))
	})
	post("rebuild", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.Rebuild(r.Context(), b.ID))
	})
	post("approve", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.Approve(b.Seed, b.Confirm))
	})
	post("regenerate", func(w http.ResponseWriter, r *http.Request, _ drillBody) {
		reply(w, ok, e.Regenerate(r.Context()))
	})
	post("replan", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.Replan(r.Context(), b.Schedule))
	})
	post("move", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		if len(b.EPIDs) != 1 {
			reply(w, nil, errors.New("give exactly one escalation policy"))
			return
		}
		reply(w, ok, e.MoveEP(r.Context(), b.EPIDs[0], b.Phase))
	})
	post("add-phases", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.AddPhases(r.Context(), b.ID, b.EPIDs, b.Schedule))
	})
	post("scope", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		res, err := e.CheckScope(r.Context(), b.ID, b.Apply)
		reply(w, res, err)
	})
	post("overlap", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.SetOverlap(b.Action, b.EPIDs))
	})
	post("discard", func(w http.ResponseWriter, r *http.Request, _ drillBody) {
		reply(w, ok, e.Discard())
	})
	post("start", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		if b.Late {
			reply(w, ok, e.StartPhaseLate(r.Context()))
			return
		}
		if b.Early {
			reply(w, ok, e.StartPhaseEarly(r.Context()))
			return
		}
		reply(w, ok, e.StartPhase(r.Context()))
	})
	post("review-now", func(w http.ResponseWriter, r *http.Request, _ drillBody) {
		reply(w, ok, e.ReviewNow())
	})
	post("end", func(w http.ResponseWriter, r *http.Request, b drillBody) {
		reply(w, ok, e.End(b.Mode))
	})
	mux.HandleFunc("/api/drill/plan.xlsx", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		b, err := e.export(q.Get("id"), q.Get("dry") == "1", PlanWorkbook)
		sendXLSX(w, "drill-plan", b, err)
	})
	mux.HandleFunc("/api/drill/report.xlsx", func(w http.ResponseWriter, r *http.Request) {
		dry := r.URL.Query().Get("dry") == "1"
		name := "drill-report"
		if dry {
			name = "drill-report-SIMULATED"
		}
		b, err := e.export(r.URL.Query().Get("id"), dry, func(d *Drill) ([]byte, error) {
			if dry && d.Simulation == nil {
				return nil, fmt.Errorf("a dry run has no report: run a mock drill")
			}
			return ReportWorkbook(d)
		})
		sendXLSX(w, name, b, err)
	})
	mux.HandleFunc("/api/audit", func(w http.ResponseWriter, r *http.Request) {
		a, err := e.store.AuditEntries()
		reply(w, a, err)
	})
	mux.HandleFunc("/api/audit.xlsx", func(w http.ResponseWriter, r *http.Request) {
		a, err := e.store.AuditEntries()
		var b []byte
		if err == nil {
			b, err = AuditWorkbook(a)
		}
		sendXLSX(w, "drill-audit", b, err)
	})
}

type drillBody struct {
	PlanRequest
	ID      string   `json:"id"`
	Seed    uint64   `json:"seed,string"`
	Confirm bool     `json:"confirm"`
	Mode    string   `json:"mode"`
	Action  string   `json:"action"` // overlap decision
	EPIDs   []string `json:"ep_ids"`
	Phase   int      `json:"phase"` // move: the phase to put the policy in; 0 leaves it out
	Late    bool     `json:"late"`  // start: begin a phase whose slot was missed
	Early   bool     `json:"early"` // start: begin a phase before its slot opens
	Apply   bool     `json:"apply"` // scope: remove what was found, not just list it
}
