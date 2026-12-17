package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

const healthLastFile = "health_last.json"

// healthJob is the running or last Health run.
type healthJob struct {
	mu      sync.Mutex
	running bool
	logs    []string
	err     string
	report  *HealthReport
}

func (j *healthJob) logf(s string) {
	j.mu.Lock()
	j.logs = append(j.logs, time.Now().Format("15:04:05")+"  "+s)
	j.mu.Unlock()
}

func (a *app) loc() *time.Location {
	loc, err := time.LoadLocation(a.store.Get().TimeZone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// loadLastHealth restores the report of the last run, so that the page has
// something to show after a restart.
func (a *app) loadLastHealth() {
	b, err := os.ReadFile(healthLastFile)
	if err != nil {
		return
	}
	var r HealthReport
	if json.Unmarshal(b, &r) == nil {
		a.health.report = &r
	}
}

func (a *app) runHealth() error {
	key := a.apiKey()
	if key == "" {
		return errors.New("No API key: set PAGERDUTY_API_KEY in .env or on the Settings tab.")
	}
	a.health.mu.Lock()
	if a.health.running {
		a.health.mu.Unlock()
		return errors.New("already running")
	}
	a.health.running, a.health.logs, a.health.err = true, nil, ""
	a.health.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		c := NewClient(key)
		if a.pdBase != "" { // set by tests
			c.base = a.pdBase
		}
		rep, err := RunHealth(ctx, a.store.Get(), c, a.snow.Get(), time.Now(), a.health.logf)
		a.health.mu.Lock()
		defer a.health.mu.Unlock()
		a.health.running = false
		if err != nil {
			a.health.err = err.Error()
			return
		}
		loc := a.loc()
		rep.withDeltas(a.healthHist.Previous(dayKey(rep.GeneratedAt, loc)))
		if err := a.healthHist.Save(rep, loc); err != nil {
			log.Printf("health history: %v", err)
			a.health.logs = append(a.health.logs, "Could not save the trend: "+err.Error())
		}
		if b, err := json.Marshal(rep); err == nil {
			_ = os.WriteFile(healthLastFile, b, 0o600)
		}
		a.health.report = rep
	}()
	return nil
}

type snowOut struct {
	SNowConfig
	Password    string `json:"password"` // never sent: see PasswordSet
	PasswordSet bool   `json:"password_set"`
}

func snowView(c SNowConfig) snowOut {
	set := c.Password != ""
	c.Password = ""
	return snowOut{SNowConfig: c, PasswordSet: set}
}

func (a *app) registerHealth(mux *http.ServeMux) {
	mux.HandleFunc("/api/health/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		if err := a.runHealth(); err != nil {
			code := 400
			if err.Error() == "already running" {
				code = 409
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 202, map[string]string{"status": "started"})
	})
	mux.HandleFunc("/api/health/state", func(w http.ResponseWriter, r *http.Request) {
		a.health.mu.Lock()
		out := map[string]any{"running": a.health.running, "logs": a.health.logs, "error": a.health.err, "report": a.health.report}
		a.health.mu.Unlock()
		out["trend"] = a.healthHist.Trend(time.Now(), a.loc())
		out["snow_ready"] = a.snow.Get().configured()
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("/api/health/snow", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var in SNowConfig
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			if err := a.snow.Set(in); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, snowView(a.snow.Get()))
	})
	mux.HandleFunc("/api/health/snow-test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		cl, err := NewSNowClient(a.snow.Get())
		if err == nil {
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			err = cl.Ping(ctx)
		}
		if err != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "message": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "message": "Connected: the account can read ServiceNow."})
	})
	mux.HandleFunc("/api/health/export.xlsx", func(w http.ResponseWriter, r *http.Request) {
		a.health.mu.Lock()
		rep := a.health.report
		a.health.mu.Unlock()
		if rep == nil {
			http.Error(w, "run the health check first", 409)
			return
		}
		b, err := HealthWorkbook(rep, a.healthHist.Trend(time.Now(), a.loc()))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="pagerduty-health-%s.xlsx"`, time.Now().Format("2006-01-02")))
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/health.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(healthJS)
	})
}
