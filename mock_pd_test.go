package main

// A small in-memory PagerDuty used by the drill tests.

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

type mockPD struct {
	mu        sync.Mutex
	srv       *httptest.Server
	eps       []string            // escalation policy IDs, all on team T1
	oncall    map[string][]string // ep -> user IDs
	services  map[string]*DrillService
	incidents map[string]*mockIncident
	calls     []string // "METHOD /path"
	n         int
	// hook may handle a request itself (returning true), e.g. to fail it
	hook func(w http.ResponseWriter, r *http.Request) bool
}

type mockIncident struct {
	Incident
	service string
}

func newMock(t *testing.T, oncall map[string][]string, eps ...string) *mockPD {
	m := &mockPD{eps: eps, oncall: oncall, services: map[string]*DrillService{}, incidents: map[string]*mockIncident{}}
	m.srv = httptest.NewServer(m)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockPD) count(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (m *mockPD) writes() int { return m.count("POST ") + m.count("PUT ") + m.count("DELETE ") }

func (m *mockPD) setHook(h func(w http.ResponseWriter, r *http.Request) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hook = h
}

func reply(w http.ResponseWriter, code int, v any) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func list(w http.ResponseWriter, key string, items any) {
	reply(w, 200, map[string]any{key: items, "more": false})
}

func (m *mockPD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.calls = append(m.calls, r.Method+" "+r.URL.Path)
	hook := m.hook
	m.mu.Unlock()
	if len(m.srv.URL)+len(r.URL.RequestURI()) > 4096 {
		reply(w, 414, "URI too long") // PagerDuty's limit
		return
	}
	if hook != nil && hook(w, r) {
		return
	}
	m.handle(w, r)
}

func (m *mockPD) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	switch {
	case r.URL.Path == "/teams":
		list(w, "teams", []Team{{ID: "T1", Name: "Team One"}})
	case r.URL.Path == "/users":
		list(w, "users", []User{{ID: "UD", Email: "drill@example.com"}})
	case r.URL.Path == "/escalation_policies":
		var out []map[string]any
		for _, id := range m.eps {
			out = append(out, map[string]any{"id": id, "name": "EP " + id, "html_url": "https://x.pagerduty.com/escalation_policies/" + id, "teams": []Ref{{ID: "T1"}}})
		}
		list(w, "escalation_policies", out)
	case r.URL.Path == "/oncalls":
		var out []map[string]any
		for _, ep := range q["escalation_policy_ids[]"] {
			for _, u := range m.oncall[ep] {
				out = append(out, map[string]any{"escalation_policy": Ref{ID: ep}, "user": Ref{ID: u, Summary: "User " + u}, "escalation_level": 1})
			}
		}
		list(w, "oncalls", out)
	case r.URL.Path == "/services" && r.Method == http.MethodGet:
		out := []*DrillService{}
		for _, s := range m.services {
			if strings.Contains(s.Name, q.Get("query")) {
				out = append(out, s)
			}
		}
		list(w, "services", out)
	case r.URL.Path == "/services" && r.Method == http.MethodPost:
		var in struct{ Service DrillService }
		_ = json.NewDecoder(r.Body).Decode(&in)
		m.n++
		s := in.Service
		s.ID, s.Teams = fmt.Sprintf("S%d", m.n), []Ref{{ID: "T1"}}
		m.services[s.ID] = &s
		reply(w, 201, map[string]any{"service": s})
	case path[0] == "services" && r.Method == http.MethodDelete:
		if m.services[path[1]] == nil {
			reply(w, 404, nil)
			return
		}
		delete(m.services, path[1])
		w.WriteHeader(204)
	case r.URL.Path == "/incidents" && r.Method == http.MethodPost:
		var in struct {
			Incident struct {
				Service     Ref    `json:"service"`
				IncidentKey string `json:"incident_key"`
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.Header.Get("From") == "" {
			reply(w, 400, "no From header")
			return
		}
		m.n++
		inc := &mockIncident{Incident{ID: fmt.Sprintf("I%d", m.n), Status: "triggered", IncidentKey: in.Incident.IncidentKey, CreatedAt: time.Now()}, in.Incident.Service.ID}
		m.incidents[inc.ID] = inc
		reply(w, 201, map[string]any{"incident": inc.Incident})
	case r.URL.Path == "/incidents":
		out := []Incident{}
		for _, id := range q["service_ids[]"] {
			for _, inc := range m.incidents {
				if inc.service == id {
					out = append(out, inc.Incident)
				}
			}
		}
		list(w, "incidents", out)
	case path[0] == "incidents" && len(path) == 3: // log entries
		inc := m.incidents[path[1]]
		at := inc.CreatedAt
		list(w, "log_entries", []map[string]any{
			{"type": "notify_log_entry", "created_at": at, "user": Ref{ID: "U-" + inc.ID, Type: "user_reference", Summary: "Resp"}, "channel": map[string]any{"type": "auto", "notification": map[string]any{"type": "ios_push_notification"}}},
			{"type": "acknowledge_log_entry", "created_at": at.Add(60 * time.Second), "agent": Ref{ID: "U-" + inc.ID, Type: "user_reference", Summary: "Resp"}},
		})
	case path[0] == "incidents" && r.Method == http.MethodPut:
		m.incidents[path[1]].Status = "resolved"
		reply(w, 200, map[string]any{})
	case path[0] == "incidents":
		reply(w, 200, map[string]any{"incident": m.incidents[path[1]].Incident})
	default:
		reply(w, 404, "unknown "+r.URL.Path)
	}
}
