package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func testSettings() Settings {
	s := defaultSettings()
	s.TimeZone = "UTC"
	return s
}

func rule(id, urgency string) NotifRule {
	var r NotifRule
	r.Urgency = urgency
	r.ContactMethod.ID = id
	return r
}

func find(t *testing.T, cs []Check, id string) Check {
	t.Helper()
	for _, c := range cs {
		if c.ID == id {
			return c
		}
	}
	t.Fatal("no check", id)
	return Check{}
}

func TestHighUrgencyMethods(t *testing.T) {
	off := false
	r3 := rule("c3", "high")
	r3.ContactMethod.Enabled = &off
	u := hUser{Rules: []NotifRule{rule("c1", "high"), rule("c1", "high"), rule("c2", "low"), r3}}
	if n := highUrgencyMethods(u); n != 1 {
		t.Fatal("distinct, enabled, high urgency only:", n)
	}
	u.Rules = append(u.Rules, rule("c4", "high"))
	if n := highUrgencyMethods(u); n != 2 {
		t.Fatal(n)
	}
}

func TestPagerDutyChecks(t *testing.T) {
	end := func(h int) *time.Time { x := t0.Add(time.Duration(h) * time.Hour); return &x }
	start := func(h int) *time.Time { x := t0.Add(time.Duration(h) * time.Hour); return &x }
	snap := &pdSnapshot{
		Now: t0, Until: t0.Add(onCallHorizon),
		Users: []hUser{
			{ID: "U1", Name: "Two methods", Rules: []NotifRule{rule("a", "high"), rule("b", "high")}},
			{ID: "U2", Name: "One method", Rules: []NotifRule{rule("a", "high")}},
			{ID: "U3", Name: "Not on call"},
		},
		Teams:   []Team{{ID: "T1", Name: "Fine"}, {ID: "T2", Name: "Small"}, {ID: "T3", Name: "No manager"}},
		Members: map[string][]Member{"T1": {{Role: "manager"}, {Role: "responder"}}, "T2": {{Role: "manager"}}, "T3": {{Role: "responder"}, {Role: "responder"}}},
		Services: []Service{
			{ID: "S1", Name: "covered", EscalationPolicy: Ref{ID: "E1"}, Integrations: []Ref{{ID: "i"}}},
			{ID: "S2", Name: "gappy", EscalationPolicy: Ref{ID: "E2"}},
			{ID: "S3", Name: "off", Status: "disabled", EscalationPolicy: Ref{ID: "E1"}},
		},
		EPs: []EscalationPolicy{{ID: "E1", Name: "E1"}, {ID: "E2", Name: "E2"}, {ID: "E3", Name: "unused"}},
		OnCalls: []Oncall{
			{EscalationPolicy: Ref{ID: "E1"}, Level: 1, User: Ref{ID: "U1"}}, // direct target: always
			{EscalationPolicy: Ref{ID: "E2"}, Level: 1, User: Ref{ID: "U2"}, Start: start(1), End: end(5)},
		},
		Triggered: []hIncident{{ID: "I1", Title: "old", CreatedAt: t0.Add(-time.Hour)}, {ID: "I2", Title: "new", CreatedAt: t0.Add(-5 * time.Minute)}},
	}
	snap.EPs[0].Rules = append(snap.EPs[0].Rules, struct {
		Targets []Ref `json:"targets"`
		Delay   int   `json:"escalation_delay_in_minutes"`
	}{})
	cs := pdChecks(snap, testSettings())

	if c := find(t, cs, "pd.oncall_now"); c.Total != 2 || c.Failing != 1 || c.Items[0].Name != "E2" {
		t.Fatalf("nobody on call now: %+v", c)
	}
	if c := find(t, cs, "pd.oncall_gaps"); c.Failing != 1 || c.Items[0].Name != "E2" {
		t.Fatalf("a gap in the next 14 days: %+v", c)
	}
	if c := find(t, cs, "pd.oncall_contacts"); c.Total != 2 || c.Failing != 1 || c.Items[0].Name != "One method" {
		t.Fatalf("contact methods: %+v", c)
	}
	if c := find(t, cs, "pd.team_size"); c.Total != 3 || c.Failing != 2 {
		t.Fatalf("teams: %+v", c)
	}
	for _, c := range cs {
		if c.ID == "pd.service_integrations" {
			t.Fatal("services without an integration are not checked")
		}
	}
	if c := find(t, cs, "pd.single_level"); c.Total != 2 || c.Failing != 1 || c.Items[0].Name != "E1" {
		t.Fatalf("one level counts, repeat or not: %+v", c)
	}
	if c := find(t, cs, "pd.unused_eps"); c.Total != 3 || c.Failing != 1 || c.Items[0].Name != "unused" {
		t.Fatalf("%+v", c)
	}
	if c := find(t, cs, "pd.stale_triggered"); c.Total != 2 || c.Failing != 1 || c.Items[0].Name != "old" {
		t.Fatalf("%+v", c)
	}
	// anything failing is never green, whatever the thresholds say
	lax := testSettings()
	lax.RedBelow, lax.AmberBelow = 10, 20
	if c := find(t, pdChecks(snap, lax), "pd.team_size"); c.Status == "green" {
		t.Fatal("a failing check is green")
	}
}

func TestEvalMappingAgainstPagerDuty(t *testing.T) {
	m := snowMapping{key: "snow.users", label: "ServiceNow users", pdKind: "PagerDuty users", match: "email",
		table: SNowTable{Table: "sys_user", IDField: "u_pagerduty_id", MatchField: "email"},
		byID:  map[string]pdTarget{"P1": {Name: "a@x.com", Label: "A"}, "P2": {Name: "b@x.com", Label: "B"}, "P3": {Name: "c@x.com", Label: "C"}}}
	rows := []map[string]string{
		{"sys_id": "1", "name": "ok", "u_pagerduty_id": "P1", "email": "A@X.com"},      // matches, ignoring case
		{"sys_id": "2", "name": "blank", "u_pagerduty_id": "", "email": "b@x.com"},     // no ID
		{"sys_id": "3", "name": "gone", "u_pagerduty_id": "PX", "email": "g@x.com"},    // ID not in PagerDuty
		{"sys_id": "4", "name": "twin1", "u_pagerduty_id": "P2", "email": "b@x.com"},   // shares P2
		{"sys_id": "5", "name": "twin2", "u_pagerduty_id": "P2", "email": "zzz@x.com"}, // shares P2, wrong email
	}
	cs := evalMapping(testSettings(), SNowConfig{URL: "https://x.service-now.com"}, m, rows)
	for _, c := range cs {
		if c.ID == "snow.users.blank" {
			t.Fatal("records with no PagerDuty ID are not checked")
		}
	}
	if c := find(t, cs, "snow.users.dangling"); c.Total != 4 || c.Failing != 1 || !strings.Contains(c.Items[0].Detail, "PX") {
		t.Fatalf("%+v", c)
	}
	if c := find(t, cs, "snow.users.shared"); c.Total != 4 || c.Failing != 2 {
		t.Fatalf("%+v", c)
	}
	if c := find(t, cs, "snow.users.match"); c.Total != 3 || c.Failing != 1 || c.Items[0].Name != "twin2" {
		t.Fatalf("%+v", c)
	}
	if c := find(t, cs, "snow.users.reverse"); c.Total != 3 || c.Failing != 1 || c.Items[0].Name != "C" {
		t.Fatalf("only P3 has no ServiceNow record: %+v", c)
	}
}

func TestAssignmentGroupsMayShareAnID(t *testing.T) {
	m := snowMapping{key: "snow.groups", label: "ServiceNow assignment groups", pdKind: "PagerDuty teams", match: "name", sharedOK: true,
		table: SNowTable{Table: "sys_user_group", IDField: "u_pagerduty_id", MatchField: "name"},
		byID:  map[string]pdTarget{"T1": {Name: "Team", Label: "Team"}}}
	rows := []map[string]string{
		{"sys_id": "1", "name": "Team", "u_pagerduty_id": "T1"},
		{"sys_id": "2", "name": "Team", "u_pagerduty_id": "T1"},
		{"sys_id": "3", "name": "Not onboarded"},
	}
	cs := evalMapping(testSettings(), SNowConfig{}, m, rows)
	for _, c := range cs {
		if c.ID == "snow.groups.shared" || c.ID == "snow.groups.blank" {
			t.Fatal("unexpected check", c.ID)
		}
		if c.Failing != 0 {
			t.Fatalf("%s: %+v", c.ID, c)
		}
	}
}

func TestSNowClientIsReadOnlyAndSafe(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var other *httptest.Server
	other = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("a request reached another host") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		user, pass, _ := r.BasicAuth()
		switch {
		case user != "svc" || pass != "s3cret":
			w.WriteHeader(401)
		case r.URL.Path == "/api/now/table/redirect":
			http.Redirect(w, r, other.URL+"/steal", 302)
		case r.URL.Path == "/api/now/table/sys_user":
			off := 0
			fmt.Sscan(r.URL.Query().Get("sysparm_offset"), &off)
			var rows []map[string]any
			for i := off; i < off+snowPage && i < 1500; i++ { // 1500 rows: two pages
				rows = append(rows, map[string]any{"sys_id": fmt.Sprint("id", i), "u_pagerduty_id": "P", "manager": map[string]any{"value": "m"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": rows})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	cfg := SNowConfig{URL: srv.URL, User: "svc", Password: "s3cret"}
	c, err := NewSNowClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.delay = func(*http.Response, int) time.Duration { return time.Millisecond }
	rows, err := c.Rows(context.Background(), SNowTable{Table: "sys_user", IDField: "u_pagerduty_id", MatchField: "email"})
	if err != nil || len(rows) != 1500 {
		t.Fatal(len(rows), err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Rows(context.Background(), SNowTable{Table: "redirect", IDField: "x"}); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatal("a redirect to another host was followed or leaked:", err)
	}
	bad, _ := NewSNowClient(SNowConfig{URL: srv.URL, User: "svc", Password: "wrong"})
	if err := bad.Ping(context.Background()); err == nil || strings.Contains(err.Error(), "wrong") || !strings.Contains(err.Error(), "401") {
		t.Fatal(err)
	}
	for _, m := range methods {
		if m != http.MethodGet {
			t.Fatal("ServiceNow was sent a", m)
		}
	}
}

func TestSNowStore(t *testing.T) {
	s := NewSNowStore(t.TempDir() + "/sn.json")
	if s.Get().Users.Table != "sys_user" || s.Get().CIs.Table != "" {
		t.Fatalf("%+v", s.Get())
	}
	c := s.Get()
	c.URL, c.User, c.Password = "https://x.service-now.com/", "svc", "pw"
	if err := s.Set(c); err != nil {
		t.Fatal(err)
	}
	c.Password = "" // blank keeps the saved one
	if err := s.Set(c); err != nil || s.Get().Password != "pw" || s.Get().URL != "https://x.service-now.com" {
		t.Fatalf("%+v %v", s.Get(), err)
	}
	for _, bad := range []string{"http://x.service-now.com", "https://x.service-now.com/path", "ftp://x"} {
		c.URL = bad
		if s.Set(c) == nil {
			t.Fatal("accepted", bad)
		}
	}
	c.URL = "https://x.service-now.com"
	c.Users.Table = "sys_user; drop"
	if s.Set(c) == nil {
		t.Fatal("accepted a malformed table name")
	}
}

func TestTrendKeepsNinetyDays(t *testing.T) {
	h, err := NewHealthHistory(t.TempDir() + "/h.json")
	if err != nil {
		t.Fatal(err)
	}
	score := func(v float64) *float64 { return &v }
	save := func(at time.Time, sc float64, failing int) {
		p := 50.0
		r := &HealthReport{GeneratedAt: at, Overall: "amber", Score: score(sc), Checks: []Check{{ID: "c", Total: 10, Failing: failing, Pct: &p}}}
		if err := h.Save(r, time.UTC); err != nil {
			t.Fatal(err)
		}
	}
	save(t0.AddDate(0, 0, -120), 10, 9) // outside the window
	save(t0.AddDate(0, 0, -30), 60, 4)
	save(t0, 80, 2)
	save(t0, 90, 1) // a later run the same day replaces the earlier
	tr := h.Trend(t0, time.UTC)
	if len(tr.Points) != 2 || *tr.Points[1].Score != 90 || tr.Change == nil || *tr.Change != 30 {
		t.Fatalf("%+v", tr)
	}
	prev := h.Previous(dayKey(t0, time.UTC))
	if prev["c"].Failing != 4 {
		t.Fatalf("%+v", prev)
	}
	rep := &HealthReport{Checks: []Check{{ID: "c", Failing: 1, Pct: new(float64)}}}
	rep.withDeltas(prev)
	if rep.Checks[0].Delta == nil || *rep.Checks[0].Delta != -3 {
		t.Fatal("delta:", rep.Checks[0].Delta)
	}
	again, err := NewHealthHistory(h.path)
	if err != nil || len(again.days) != 2 {
		t.Fatal("not saved:", err)
	}
}

// fakeAccount serves a small PagerDuty account and records every request.
func fakeAccount(t *testing.T) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var calls []string
	list := func(w http.ResponseWriter, key string, items any) {
		_ = json.NewEncoder(w).Encode(map[string]any{key: items, "more": false})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/users":
			list(w, "users", []map[string]any{{"id": "U1", "name": "Una", "email": "una@x.com", "notification_rules": []map[string]any{
				{"urgency": "high", "contact_method": map[string]any{"id": "a"}}, {"urgency": "high", "contact_method": map[string]any{"id": "b"}}}}})
		case "/teams":
			list(w, "teams", []Team{{ID: "T1", Name: "Team"}})
		case "/teams/T1/members":
			list(w, "members", []Member{{Role: "manager"}, {Role: "responder"}})
		case "/services":
			list(w, "services", []map[string]any{{"id": "S1", "name": "svc", "escalation_policy": map[string]any{"id": "E1"}, "integrations": []map[string]any{{"id": "i"}}}})
		case "/escalation_policies":
			list(w, "escalation_policies", []map[string]any{{"id": "E1", "name": "ep", "num_loops": 1}})
		case "/oncalls":
			list(w, "oncalls", []map[string]any{{"escalation_policy": map[string]any{"id": "E1"}, "escalation_level": 1, "user": map[string]any{"id": "U1"}}})
		case "/incidents":
			list(w, "incidents", []hIncident{})
		case "/analytics/metrics/incidents/all":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []analyticsRow{{Count: 7, MeanFirstAck: 120, MeanResolve: 7200}}})
		case "/analytics/metrics/incidents/services":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []analyticsRow{{ServiceName: "svc", Count: 7}}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestRunHealthMakesNoChanges(t *testing.T) {
	pd, calls := fakeAccount(t)
	sn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("ServiceNow was sent a", r.Method)
		}
		var rows []map[string]any
		switch r.URL.Path {
		case "/api/now/table/sys_user":
			rows = []map[string]any{{"sys_id": "1", "name": "Una", "email": "una@x.com", "u_pagerduty_id": "U1"}}
		case "/api/now/table/sys_user_group":
			rows = []map[string]any{{"sys_id": "2", "name": "Team", "u_pagerduty_id": "T9"}} // not a PagerDuty team
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": rows})
	}))
	defer sn.Close()
	c := NewClient("key")
	c.base = pd.URL
	c.delay = func(*http.Response, int) time.Duration { return time.Millisecond }
	cfg := defaultSNowConfig()
	cfg.URL, cfg.User, cfg.Password = sn.URL, "svc", "pw"
	rep, err := RunHealth(context.Background(), testSettings(), c, cfg, t0, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range *calls {
		if !strings.HasPrefix(call, "GET ") && !strings.HasPrefix(call, "POST /analytics/metrics/") {
			t.Fatal("PagerDuty was sent", call)
		}
	}
	if c := find(t, rep.Checks, "pd.oncall_contacts"); c.Failing != 0 || c.Total != 1 {
		t.Fatalf("%+v", c)
	}
	if c := find(t, rep.Checks, "snow.users.match"); c.Failing != 0 || c.Total != 1 {
		t.Fatalf("%+v", c)
	}
	if c := find(t, rep.Checks, "snow.groups.dangling"); c.Failing != 1 {
		t.Fatalf("%+v", c)
	}
	if c := find(t, rep.Checks, "pd.mtta_mttr"); c.Status != "info" || !strings.Contains(c.Note, "2.0 min") {
		t.Fatalf("%+v", c)
	}
	if rep.Overall == "" || rep.Score == nil || len(rep.Sections) != len(healthSections) {
		t.Fatalf("%+v", rep)
	}
	if b, err := HealthWorkbook(rep, HealthTrend{}); err != nil || len(b) == 0 {
		t.Fatal("export:", err)
	}
}

func TestHealthWithoutServiceNow(t *testing.T) {
	pd, _ := fakeAccount(t)
	c := NewClient("key")
	c.base = pd.URL
	rep, err := RunHealth(context.Background(), testSettings(), c, defaultSNowConfig(), t0, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if c := find(t, rep.Checks, "snow.setup"); c.Status != "na" || !strings.Contains(c.Note, "not set up") {
		t.Fatalf("%+v", c)
	}
	if rep.Sections[2].Status != "na" {
		t.Fatalf("%+v", rep.Sections)
	}
}
