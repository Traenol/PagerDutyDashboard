package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // embed the IANA zone database: Windows machines without Go have none
)

//go:embed web/index.html
var indexHTML []byte

//go:embed web/drill.js
var drillJS []byte

//go:embed web/health.js
var healthJS []byte

type job struct {
	mu      sync.Mutex
	running bool
	logs    []string
	err     string
	report  *Report
}

func (j *job) logf(s string) {
	j.mu.Lock()
	j.logs = append(j.logs, time.Now().Format("15:04:05")+"  "+s)
	j.mu.Unlock()
}

type app struct {
	drill      *Engine
	reviews    *ReviewStore
	history    *HistoryStore
	store      *Store
	snow       *SNowStore
	health     healthJob
	healthHist *HealthHistory
	pdBase     string
	env        map[string]string
	job        job
}

func (a *app) apiKey() string {
	if k := a.store.Get().APIKey; k != "" {
		return k
	}
	if k := os.Getenv("PAGERDUTY_API_KEY"); k != "" {
		return k
	}
	return a.env["PAGERDUTY_API_KEY"]
}

// operator names the person using the app, for the audit log.
func operator() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "local user"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// guard blocks DNS-rebinding (Host check) and cross-site writes (custom header).
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "127.0.0.1" && host != "localhost" && host != "[::1]" && host != "::1" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Header.Get("X-Requested-With") != "pd-readiness" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) settingsOut() map[string]any {
	s := a.store.Get()
	key := a.apiKey()
	masked := ""
	if len(key) > 4 {
		masked = strings.Repeat("•", 8) + key[len(key)-4:]
	} else if key != "" {
		masked = "••••"
	}
	src := "none"
	if s.APIKey != "" {
		src = "settings"
	} else if key != "" {
		src = ".env"
	}
	s.APIKey = ""
	return map[string]any{"settings": s, "key_hint": masked, "key_source": src}
}

// saveHistory records rep, with the review decisions applied, as the snapshot
// of the day it ran. A failure is logged; the review itself still stands.
// The caller holds a.job.mu.
func (a *app) saveHistory(rep *Report) {
	if a.history == nil || rep == nil {
		return
	}
	if err := a.history.Save(a.reviews.Apply(rep)); err != nil {
		log.Printf("burndown history: %v", err)
		a.job.logs = append(a.job.logs, time.Now().Format("15:04:05")+"  Could not save burndown history: "+err.Error())
	}
}

// burndown is the history of the season of the current report, or of the
// season in Settings before any run.
func (a *app) burndown() *Burndown {
	if a.history == nil || !a.store.Get().ShowBurndown { // hidden in Settings
		return nil
	}
	a.job.mu.Lock()
	rep := a.job.report
	a.job.mu.Unlock()
	start, target := a.store.Get().SeasonStart, a.store.Get().TargetDate
	if rep != nil && rep.SeasonStart != "" {
		start, target = rep.SeasonStart, rep.TargetDate
	}
	return BuildBurndown(a.history.Season(start, target))
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var in Settings
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			in.ExcludedUsers, in.ExcludedTeams, in.ExcludedServices = cleanList(in.ExcludedUsers), cleanList(in.ExcludedTeams), cleanList(in.ExcludedServices)
			in.IncludedTeams, in.EmailOnlyTeams = cleanList(in.IncludedTeams), cleanList(in.EmailOnlyTeams)
			if in.IncludedEPs == nil { // chosen on the review page, not the Settings form
				in.IncludedEPs = a.store.Get().IncludedEPs
			}
			if _, err := time.LoadLocation(in.TimeZone); err != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid time zone"})
				return
			}
			loc, _ := time.LoadLocation(in.TimeZone)
			if _, _, _, err := resolveDates(in, loc); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			if err := a.store.Set(in); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, a.settingsOut())
	})
	mux.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		key := a.apiKey()
		if key == "" {
			writeJSON(w, 400, map[string]string{"error": "No API key: set PAGERDUTY_API_KEY in .env or on the Settings tab."})
			return
		}
		a.job.mu.Lock()
		if a.job.running {
			a.job.mu.Unlock()
			writeJSON(w, 409, map[string]string{"error": "already running"})
			return
		}
		a.job.running, a.job.logs, a.job.err = true, nil, ""
		a.job.mu.Unlock()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			rep, err := Analyze(ctx, a.store.Get(), key, a.job.logf)
			a.job.mu.Lock()
			defer a.job.mu.Unlock()
			a.job.running = false
			if err != nil {
				a.job.err = err.Error()
				return
			}
			a.job.report = rep
			a.saveHistory(rep)
		}()
		writeJSON(w, 202, map[string]string{"status": "started"})
	})
	mux.HandleFunc("/api/serviceless", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "PUT only", 405)
			return
		}
		var in struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		s := a.store.Get()
		s.APIKey = "" // keep the saved key
		s.IncludedEPs = cleanList(in.IDs)
		if err := a.store.Set(s); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"included": len(s.IncludedEPs)})
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		a.job.mu.Lock()
		defer a.job.mu.Unlock()
		writeJSON(w, 200, map[string]any{"running": a.job.running, "logs": a.job.logs, "error": a.job.err, "report": a.reviews.Apply(a.job.report)})
	})
	mux.HandleFunc("/api/schedule-review", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		var in struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		a.job.mu.Lock()
		rep := a.job.report
		a.job.mu.Unlock()
		row, ok := findReviewRow(rep, in.ID)
		if !ok {
			writeJSON(w, 409, map[string]string{"error": "that row is not in the current review: run the review again"})
			return
		}
		if err := a.reviews.Set(row, in.Status, operator()); err != nil {
			log.Printf("schedule review: %v", err)
			writeJSON(w, 500, map[string]string{"error": "could not save: " + err.Error()})
			return
		}
		a.job.mu.Lock()
		a.saveHistory(rep) // the decision changes the day's numbers
		a.job.mu.Unlock()
		writeJSON(w, 200, map[string]any{"report": a.reviews.Apply(rep)})
	})
	mux.HandleFunc("/api/history", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.burndown())
	})
	mux.HandleFunc("/api/history/template.csv", func(w http.ResponseWriter, r *http.Request) {
		st := a.store.Get()
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="readiness-history-manual.csv"`)
		_, _ = w.Write(ManualTemplate(st.SeasonStart, st.TargetDate))
	})
	mux.HandleFunc("/api/history/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", 405)
			return
		}
		const maxUpload = 100 << 20
		r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			writeJSON(w, 400, map[string]string{"error": "could not read the upload (100 MB at most): " + err.Error()})
			return
		}
		files, names := map[string][]byte{}, []string{}
		for _, fh := range r.MultipartForm.File["files"] {
			f, err := fh.Open()
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": fh.Filename + ": " + err.Error()})
				return
			}
			b, err := readAllLimited(f, maxUpload)
			f.Close()
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": fh.Filename + ": " + err.Error()})
				return
			}
			name := fh.Filename
			for i := 2; files[name] != nil; i++ { // two files of the same name
				name = fmt.Sprintf("%s (%d)", fh.Filename, i)
			}
			files[name], names = b, append(names, name)
		}
		if len(names) == 0 {
			writeJSON(w, 400, map[string]string{"error": "no files chosen"})
			return
		}
		st := a.store.Get()
		res, err := a.history.importFiles(files, names, st.SeasonStart, st.TargetDate)
		if err != nil {
			log.Printf("history import: %v", err)
			writeJSON(w, 500, map[string]any{"error": "could not save the history: " + err.Error(), "results": res})
			return
		}
		writeJSON(w, 200, map[string]any{"results": res, "burndown": a.burndown()})
	})
	mux.HandleFunc("/api/report.xlsx", func(w http.ResponseWriter, r *http.Request) {
		a.job.mu.Lock()
		rep := a.job.report
		a.job.mu.Unlock()
		if rep == nil {
			http.Error(w, "run the review first", 409)
			return
		}
		b, err := BuildWorkbook(a.reviews.Apply(rep), a.burndown())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="pagerduty-readiness-%s.xlsx"`, time.Now().Format("2006-01-02")))
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/drill.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(drillJS)
	})
	a.registerHealth(mux)
	if a.drill != nil {
		a.drill.register(mux)
	}
	return guard(mux)
}

func main() {
	env := loadDotEnv(".env")
	port := os.Getenv("PORT")
	if port == "" {
		port = env["PORT"]
	}
	if port == "" {
		port = "8765"
	}
	reviews, err := NewReviewStore("schedule_reviews.json")
	if err != nil {
		log.Fatal(err)
	}
	history, err := NewHistoryStore("readiness_history.json")
	if err != nil {
		log.Fatal(err)
	}
	healthHist, err := NewHealthHistory("health_history.json")
	if err != nil {
		log.Fatal(err)
	}
	a := &app{store: NewStore("settings.json"), env: env, reviews: reviews, history: history, snow: NewSNowStore("servicenow.json"), healthHist: healthHist}
	a.loadLastHealth()
	addr := "127.0.0.1:" + port
	// take the port first: a second copy must not resume and run the same drill
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	drills, err := NewDrillStore("drill_data")
	if err != nil {
		log.Fatal(err)
	}
	a.drill, err = NewEngine(drills, func() (*Client, error) {
		key := a.apiKey()
		if key == "" {
			return nil, errors.New("no API key: set PAGERDUTY_API_KEY in .env or on the Settings tab")
		}
		return NewClient(key), nil
	}, func() []string { return a.store.Get().IncludedTeams }, operator())
	if err != nil {
		log.Fatal(err)
	}
	a.drill.timeZone = func() string { return a.store.Get().TimeZone }
	a.drill.thresholds = func() (float64, float64) {
		s := a.store.Get()
		return s.RedBelow, s.AmberBelow
	}
	a.drill.Resume()
	log.Printf("PagerDuty Readiness dashboard: http://%s", addr)
	srv := &http.Server{Addr: addr, Handler: a.routes()}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Println("Shutting down…")
		sc, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sc)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	a.drill.Stop(10 * time.Second) // finish the current drill step
}
