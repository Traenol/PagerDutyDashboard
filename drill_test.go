package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- plan generation ----

func checkPartition(t *testing.T, users [][]string, bins [][]int, size int) {
	t.Helper()
	seen := map[int]bool{}
	for _, b := range bins {
		if len(b) == 0 || len(b) > size {
			t.Fatalf("phase size %d", len(b))
		}
		inPhase := map[string]bool{}
		for _, x := range b {
			if seen[x] {
				t.Fatalf("EP %d planned twice", x)
			}
			seen[x] = true
			mine := map[string]bool{}
			for _, u := range users[x] {
				if inPhase[u] && !mine[u] {
					t.Fatalf("user %s appears twice in a phase", u)
				}
				inPhase[u], mine[u] = true, true
			}
		}
	}
	if len(seen) != len(users) {
		t.Fatalf("%d of %d EPs planned", len(seen), len(users))
	}
}

func TestPartitionAssignsEveryEPOnceWithoutSharedUsers(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	users := make([][]string, 150)
	for i := range users {
		for k := 0; k < 1+r.IntN(3); k++ {
			users[i] = append(users[i], fmt.Sprint("u", r.IntN(200)))
		}
	}
	checkPartition(t, users, partitionEPs(users, 20, 7), 20)
}

// A crown graph: x_i shares a user with y_j for every i != j. Taking EPs in the
// given order, greedy placement pairs x_i with y_i and needs 20 phases.
func TestPartitionBeatsGreedy(t *testing.T) {
	const n = 20
	users := make([][]string, 2*n)
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if i != j {
				u := fmt.Sprintf("u%d-%d", i, j)
				users[2*i] = append(users[2*i], u)
				users[2*j+1] = append(users[2*j+1], u)
			}
		}
	}
	g := conflictGraph(users)
	greedy := &partition{g: g, size: n, where: make([]int, 2*n)}
	for x := range users {
		b := 0
		for b < len(greedy.bins) && !greedy.fits(x, b) {
			b++
		}
		if b == len(greedy.bins) {
			greedy.bins = append(greedy.bins, nil)
		}
		greedy.put(x, b)
	}
	if len(greedy.bins) <= 2 {
		t.Fatalf("test is too easy: greedy used %d phases", len(greedy.bins))
	}
	for seed := uint64(0); seed < 5; seed++ {
		bins := partitionEPs(users, n, seed)
		checkPartition(t, users, bins, n)
		if len(bins) != 2 || len(bins[0]) != n || len(bins[1]) != n {
			t.Fatalf("seed %d: %d phases", seed, len(bins))
		}
	}
}

func TestNoOnCallsAndShortPhaseNotes(t *testing.T) {
	eps := []*PlanEP{
		{EPID: "A", Name: "Alpha", Users: []UserRef{{"1", "Ann"}}},
		{EPID: "B", Name: "Bravo", Users: []UserRef{{"1", "Ann"}}},
		{EPID: "C", Name: "Empty"},
	}
	plan := &Plan{Seed: 3}
	ids := assignPhases(plan, eps, 1, 20)
	if len(ids) != 2 {
		t.Fatalf("phases: %v", ids)
	}
	if eps[2].FailReason != reasonNoOncalls || eps[2].Phase != 0 {
		t.Fatalf("no-on-call EP: %+v", eps[2])
	}
	notes := strings.Join(plan.Notes, "\n")
	for _, want := range []string{"Alpha", "Bravo", "Ann", "has 1 of 20"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("notes missing %q:\n%s", want, notes)
		}
	}
}

func TestServiceNames(t *testing.T) {
	if got := serviceName("DRILL-<RunLabel>-<EPName>", "Q1", "A/B <x> & y", ""); got != "DRILL-Q1-A-B -x- - y" {
		t.Fatalf("%q", got)
	}
	for _, bad := range []string{"", "x-<Nope>"} {
		if checkTemplate(bad, "r") == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if checkTemplate("<RunLabel>-<EPName>", "") == nil {
		t.Fatal("missing run label accepted")
	}
}

// ---- engine ----

func testEngine(t *testing.T, m *mockPD, dir string) *Engine {
	t.Helper()
	store, err := NewDrillStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(store, func() (*Client, error) {
		c := NewClient("secret-key")
		c.base = m.srv.URL
		c.delay = func(*http.Response, int) time.Duration { return time.Millisecond }
		return c, nil
	}, func() []string { return []string{"T1"} }, "tester")
	if err != nil {
		t.Fatal(err)
	}
	e.wait, e.poll, e.retry = 50*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { e.Stop(5 * time.Second) })
	return e
}

func twoEPs(t *testing.T) *mockPD {
	return newMock(t, map[string][]string{"E1": {"U1"}, "E2": {"U2"}}, "E1", "E2")
}

var testRequest = PlanRequest{DrillConfig: DrillConfig{TeamIDs: []string{"T1"}, NameTemplate: "DRILL-<EPName>", FromEmail: "drill@example.com"}}

func approved(t *testing.T, e *Engine) *Drill {
	t.Helper()
	if err := e.CreatePlan(context.Background(), testRequest); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	return d
}

func start(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.StartPhase(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func until(t *testing.T, e *Engine, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		e.mu.Lock()
		done := ok()
		e.mu.Unlock()
		if done {
			return
		}
	}
	t.Fatal("timed out waiting for " + what)
}

func idle(e *Engine) {
	e.mu.Lock()
	done := e.running
	e.mu.Unlock()
	if done != nil {
		<-done
	}
}

func TestApprovalGatingAndLocking(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	ctx := context.Background()
	if err := e.CreatePlan(ctx, testRequest); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if d.Status != StatusAwaiting {
		t.Fatal(d.Status)
	}
	if err := e.StartPhase(ctx); err == nil {
		t.Fatal("started before approval")
	}
	if e.Approve(d.Plan.Seed, false) == nil {
		t.Fatal("approved without confirmation")
	}
	if e.Approve(d.Plan.Seed+1, true) == nil {
		t.Fatal("approved a plan that was not reviewed")
	}
	if m.writes() != 0 {
		t.Fatal("planning wrote to PagerDuty")
	}
	if e.CreatePlan(ctx, testRequest) == nil {
		t.Fatal("second active drill")
	}
	if err := e.Regenerate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	if e.Regenerate(ctx) == nil {
		t.Fatal("approved plan was regenerated")
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	req := testRequest
	req.DryRun = true
	if err := e.CreatePlan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "drills", "*"))
	if m.writes() != 0 || len(files) != 0 || e.active() != nil {
		t.Fatal("dry run left something behind", m.writes(), files)
	}
	if a, _ := e.store.AuditEntries(); len(a) != 1 || a[0].Action != "dry run" {
		t.Fatalf("audit: %+v", a)
	}
	if _, err := e.export("", true, PlanWorkbook); err != nil {
		t.Fatal(err)
	}
}

func savedDrill(t *testing.T, dir, id string) *Drill {
	b, err := os.ReadFile(filepath.Join(dir, "drills", id+".json"))
	if err != nil {
		t.Error(err)
		return &Drill{}
	}
	if strings.Contains(string(b), "secret-key") {
		t.Error("API key saved")
	}
	d := &Drill{}
	if err := json.Unmarshal(b, d); err != nil {
		t.Error(err)
	}
	return d
}

func TestPhaseSavesReportBeforeResolveAndCleanup(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	d := approved(t, e)
	checked := 0
	m.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			s := savedDrill(t, dir, d.ID)
			if s.Report == nil || s.Report.Overall.Reviewed != 2 || !s.Phases[0].Reported {
				t.Errorf("%s before the report was saved", r.Method)
			}
			checked++
		}
		return false
	})
	start(t, e)
	until(t, e, "phase done", func() bool { return d.Phases[0].Status == PhaseDone })
	if checked != 4 || len(m.services) != 0 {
		t.Fatal("resolve/delete calls", checked, len(m.services))
	}
	r := d.Report
	if r.Overall.Acknowledged != 2 || *r.Overall.MTTASeconds != 60 || r.ByType["push"] != 2 || r.Overall.Ackers != 2 || *r.Overall.PctAcknowledged != 100 {
		t.Fatalf("report: %+v", r.Overall)
	}
	if _, err := e.export(d.ID, false, ReportWorkbook); err != nil {
		t.Fatal(err)
	}
	if err := e.StartPhase(context.Background()); err == nil {
		t.Fatal("started with no unused EPs")
	}
}

// crash stops the engine from inside a request, as if the app died there.
func crashOn(m *mockPD, e *Engine, match func(*http.Request) bool) {
	m.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if match(r) {
			e.Stop(0)
		}
		return false
	})
}

func TestCrashDuringReviewResumesWithoutRepeating(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	d := approved(t, e)
	crashOn(m, e, func(r *http.Request) bool { return r.Method == http.MethodPut })
	start(t, e)
	idle(e)
	s := savedDrill(t, dir, d.ID)
	if p := s.Phases[0]; p.Status != PhaseReviewing || !p.Reported || p.Cleaned {
		t.Fatalf("unexpected state at crash: %+v", p)
	}
	logs := m.count("GET /incidents/I")
	posts := m.count("POST ")
	m.setHook(nil)
	e2 := testEngine(t, m, dir)
	e2.Resume()
	d2 := e2.findLocked(d.ID)
	until(t, e2, "resumed review", func() bool { return d2.Phases[0].Status == PhaseDone })
	if m.count("POST ") != posts || len(m.services) != 0 {
		t.Fatal("recreated or left services")
	}
	// only the pre-resolve status check re-reads an incident; no log entries again
	if n := m.count("GET /incidents/I") - logs; n > 1 {
		t.Fatal("gathered again:", n)
	}
	if d2.Report.Overall.Acknowledged != 2 || d2.Phases[0].Items[0].Gathered == nil {
		t.Fatal("gathered data lost")
	}
}

func TestCrashDuringCreationDoesNotDuplicate(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	d := approved(t, e)
	crashOn(m, e, func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/services" })
	start(t, e)
	idle(e)
	m.setHook(nil)
	// as if the response never arrived: the service exists but was not recorded
	s := savedDrill(t, dir, d.ID)
	s.Phases[0].Items[0].ServiceID = ""
	store, _ := NewDrillStore(dir)
	if err := store.Save(s); err != nil {
		t.Fatal(err)
	}
	e2 := testEngine(t, m, dir)
	e2.Resume()
	d2 := e2.findLocked(d.ID)
	until(t, e2, "phase done", func() bool { return d2.Phases[0].Status == PhaseDone })
	if m.count("POST /services") != 2 || m.count("POST /incidents") != 2 || len(m.incidents) != 2 || len(m.services) != 0 {
		t.Fatal(m.count("POST /services"), m.count("POST /incidents"), len(m.services))
	}
}

func TestRestartKeepsTheReviewClock(t *testing.T) {
	m := twoEPs(t)
	dir := t.TempDir()
	e := testEngine(t, m, dir)
	e.wait = time.Hour
	d := approved(t, e)
	start(t, e)
	until(t, e, "waiting", func() bool { return d.Phases[0].Status == PhaseWaiting })
	e.Stop(time.Second)
	due := *savedDrill(t, dir, d.ID).Phases[0].ReviewDueAt

	e2 := testEngine(t, m, dir)
	e2.Resume()
	d2 := e2.findLocked(d.ID)
	time.Sleep(30 * time.Millisecond)
	e2.mu.Lock()
	same := d2.Phases[0].Status == PhaseWaiting && d2.Phases[0].ReviewDueAt.Equal(due)
	e2.mu.Unlock()
	if !same {
		t.Fatal("timer was not restored")
	}
	e2.Stop(time.Second)

	e3 := testEngine(t, m, dir)
	e3.now = func() time.Time { return due.Add(time.Minute) } // app was down past the due time
	e3.Resume()
	d3 := e3.findLocked(d.ID)
	until(t, e3, "immediate review", func() bool { return d3.Phases[0].Status == PhaseDone })
}

// After approval on-calls are not checked again: a phase runs as planned even if
// people now share policies or a policy has nobody on call.
func TestNoRecheckAfterApprovalAndReplan(t *testing.T) {
	m := newMock(t, map[string][]string{"E1": {"U1"}, "E2": {"U2"}, "E3": {"U3"}}, "E1", "E2", "E3")
	e := testEngine(t, m, t.TempDir())
	d := approved(t, e)
	ctx := context.Background()
	if err := e.Replan(ctx); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusAwaiting || len(d.Phases) != 1 {
		t.Fatal(d.Status, len(d.Phases))
	}
	if err := e.StartPhase(ctx); err == nil {
		t.Fatal("re-planned phases ran without approval")
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.oncall["E2"] = []string{"U1"}
	m.oncall["E3"] = nil
	m.mu.Unlock()
	before := m.count("GET /oncalls")
	start(t, e)
	until(t, e, "phase done", func() bool { return d.Phases[0].Status == PhaseDone })
	if m.count("GET /oncalls") != before || m.count("POST /incidents") != 3 || d.Report.Overall.FailedEPs != 0 {
		t.Fatal(m.count("GET /oncalls")-before, m.count("POST /incidents"), d.Report.Overall.FailedEPs)
	}
}

func TestFailuresDoNotStopThePhaseAndEndRetriesCleanup(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	d := approved(t, e)
	posts := 0
	m.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/incidents":
			m.mu.Lock()
			posts++
			bad := posts == 1
			m.mu.Unlock()
			if bad {
				reply(w, 400, "nope")
				return true
			}
		case r.Method == http.MethodDelete:
			reply(w, 400, "cannot delete")
			return true
		}
		return false
	})
	start(t, e)
	until(t, e, "phase done", func() bool { return d.Phases[0].Status == PhaseDone })
	if d.Report.Overall.Incidents != 1 || d.Report.Overall.FailedEPs != 1 || d.Report.CleanupFailures != 2 {
		t.Fatalf("%+v cleanup=%d", d.Report.Overall, d.Report.CleanupFailures)
	}
	m.setHook(nil)
	if err := e.End(""); err != nil {
		t.Fatal(err)
	}
	until(t, e, "ended", func() bool { return d.Status == StatusEnded })
	if len(m.services) != 0 || d.Report.CleanupFailures != 0 {
		t.Fatal("services left", len(m.services))
	}
}

func TestEndCancelsARunningPhase(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	e.wait = time.Hour
	d := approved(t, e)
	start(t, e)
	until(t, e, "waiting", func() bool { return d.Phases[0].Status == PhaseWaiting })
	if e.End("") == nil {
		t.Fatal("ended a running phase without a choice")
	}
	if err := e.End(EndCancel); err != nil {
		t.Fatal(err)
	}
	until(t, e, "ended", func() bool { return d.Status == StatusEnded })
	if len(m.services) != 0 || m.count("PUT ") != 2 || d.Phases[0].Status != PhaseCancelled {
		t.Fatal(len(m.services), m.count("PUT "), d.Phases[0].Status)
	}
	if err := e.CreatePlan(context.Background(), testRequest); err != nil {
		t.Fatal("new drill after end:", err)
	}
}

// ---- metrics ----

func TestMetrics(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	entry := func(typ, user, notif string, after time.Duration) json.RawMessage {
		le := map[string]any{"type": typ, "created_at": t0.Add(after)}
		ref := Ref{ID: user, Type: "user_reference", Summary: user}
		if typ == "notify_log_entry" {
			le["user"] = ref
			le["channel"] = map[string]any{"type": "auto", "notification": map[string]any{"type": notif}}
		} else {
			le["agent"] = ref
		}
		b, _ := json.Marshal(le)
		return b
	}
	item := func(team string, logs ...json.RawMessage) *Item {
		inc, _ := json.Marshal(Incident{ID: "i", Status: "triggered", CreatedAt: t0, HTMLURL: "https://x.pagerduty.com/incidents/i"})
		return &Item{TeamID: team, TeamName: team, EPName: "ep", IncidentID: "i", Gathered: &Gathered{Incident: inc, LogEntries: logs}}
	}
	d := &Drill{
		Config: DrillConfig{TeamIDs: []string{"A", "B"}, TeamNames: []string{"A", "B"}},
		Plan:   Plan{EPs: []*PlanEP{{Name: "dead", TeamID: "B", TeamName: "B", FailReason: reasonNoOncalls}}},
		Phases: []*Phase{{Number: 1, StartedAt: &t0, Items: []*Item{
			item("A", entry("notify_log_entry", "u1", "sms", 0), entry("notify_log_entry", "u2", "phone", 0),
				entry("acknowledge_log_entry", "u1", "", 4*time.Minute), entry("acknowledge_log_entry", "u2", "", 2*time.Minute)),
			item("A", entry("notify_log_entry", "u1", "email", 0)),
			// resolved without acknowledging: the resolve counts as the acknowledgement
			item("B", entry("notify_log_entry", "u3", "slack", 0), entry("resolve_log_entry", "u3", "", time.Minute)),
		}}},
	}
	r := buildReport(d, t0)
	a, b := r.Teams[0], r.Teams[1]
	if *a.MTTASeconds != 120 || a.Responders != 2 || a.Ackers != 2 || *a.PctAcknowledged != 50 {
		t.Fatalf("A: %+v", a)
	}
	if *b.MTTASeconds != 60 || b.Ackers != 1 || b.Timely != 1 || b.Levels[0] != 1 || *b.PctAcknowledged != 100 || b.Acknowledged != 1 || b.ResolvedUnacked != 1 || *b.PctResolved != 100 || b.FailedEPs != 1 {
		t.Fatalf("B: %+v", b)
	}
	listed := false
	for _, i := range r.Incidents {
		listed = listed || i.Outcome == "resolved without acknowledgement"
		if i.URL != "https://x.pagerduty.com/incidents/i" {
			t.Fatal("incident link missing:", i.URL)
		}
	}
	if !listed {
		t.Fatal("an incident resolved without acknowledging is not listed as such")
	}
	o := r.Overall
	if o.Incidents != 3 || o.Responders != 3 || o.Ackers != 3 || r.Notifications != 4 || r.ByType["other"] != 1 || r.ByType["sms"] != 1 || r.EPsRun != 3 || r.PhasesRun != 1 {
		t.Fatalf("overall: %+v %v", o, r.ByType)
	}
}

func TestReviewNowEndsARunningPhaseEarly(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	e.wait = time.Hour
	d := approved(t, e)
	if e.ReviewNow() == nil {
		t.Fatal("ended a phase that is not running")
	}
	start(t, e)
	until(t, e, "waiting", func() bool { return d.Phases[0].Status == PhaseWaiting })
	if err := e.ReviewNow(); err != nil {
		t.Fatal(err)
	}
	until(t, e, "done", func() bool { return d.Phases[0].Status == PhaseDone })
	if len(m.services) != 0 || d.Report == nil || !d.Phases[0].Reported {
		t.Fatal(len(m.services), d.Report != nil)
	}
	if d.Status != StatusApproved || d.Ending != "" {
		t.Fatal("the drill itself must not end:", d.Status, d.Ending)
	}
	if e.ReviewNow() == nil {
		t.Fatal("ended a phase twice")
	}
	a, err := e.store.AuditEntries()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range a {
		if x.Action == "phase end early" && x.Result == "ok" {
			n++
		}
	}
	if n != 1 {
		t.Fatal("audit entries:", n)
	}
}
