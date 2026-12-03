package main

// The cumulative drill report, computed only from saved drill data.

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

var notifyTypes = []string{"push", "sms", "phone", "email", "other"}

type Stats struct {
	Team            string   `json:"team"`
	Incidents       int      `json:"incidents"` // created
	Reviewed        int      `json:"reviewed"`  // with gathered data: the denominator
	Acknowledged    int      `json:"acknowledged"`
	Resolved        int      `json:"resolved"`     // by a responder, before review
	MTTASeconds     *float64 `json:"mtta_seconds"` // nil: n/a
	PctAcknowledged *float64 `json:"pct_acked"`    // nil: n/a
	PctResolved     *float64 `json:"pct_resolved"` // nil: n/a
	Responders      int      `json:"responders"`   // distinct users notified
	Ackers          int      `json:"ackers"`       // distinct users who acknowledged
	FailedEPs       int      `json:"failed_eps"`   // plan, run-time and creation failures
	FailureReasons  []string `json:"fail_reasons"` // "EP: reason"
}

type PhaseRow struct {
	Number    int        `json:"number"`
	Status    string     `json:"status"`
	EPs       int        `json:"eps"`
	Incidents int        `json:"incidents"`
	StartedAt *time.Time `json:"started_at"`
	ReviewDue *time.Time `json:"review_due_at"`
	EndedAt   *time.Time `json:"ended_at"`
}

type FailureRow struct {
	Kind        string `json:"kind"`
	Phase       int    `json:"phase"`
	Team        string `json:"team"`
	EP          string `json:"ep"`
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
	Error       string `json:"error"`
}

type IncidentRow struct {
	Phase       int        `json:"phase"`
	Team        string     `json:"team"`
	EP          string     `json:"ep"`
	Service     string     `json:"service"`
	IncidentID  string     `json:"incident_id"`
	URL         string     `json:"url"`
	CreatedAt   *time.Time `json:"created_at"`
	Status      string     `json:"status_at_gather"`
	MTTASeconds *float64   `json:"mtta_seconds"`
	Notified    []string   `json:"notified"`      // "name (types)"
	Notices     int        `json:"notifications"` // count
	Acks        []string   `json:"acks"`          // "name at time"
	Escalations int        `json:"escalations"`
	ResolvedBy  string     `json:"resolved_by"`
}

type DrillReport struct {
	RedBelow        float64        `json:"red_below"`
	AmberBelow      float64        `json:"amber_below"`
	GeneratedAt     time.Time      `json:"generated_at"`
	Overall         Stats          `json:"overall"`
	PhasesRun       int            `json:"phases_run"`
	EPsRun          int            `json:"eps_run"`
	Notifications   int            `json:"notifications"`
	ByType          map[string]int `json:"by_type"`
	CleanupFailures int            `json:"cleanup_failures"`
	Teams           []Stats        `json:"teams"`
	Phases          []PhaseRow     `json:"phases"`
	Failures        []FailureRow   `json:"failures"`
	Incidents       []IncidentRow  `json:"incidents"`
}

type logEntry struct {
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	Agent     *Ref      `json:"agent"`
	User      *Ref      `json:"user"`
	Channel   struct {
		Type         string `json:"type"`
		Notification struct {
			Type string `json:"type"`
		} `json:"notification"`
	} `json:"channel"`
}

func notifyType(s string) string {
	for _, t := range notifyTypes[:4] {
		if strings.Contains(s, t) { // e.g. ios_push_notification
			return t
		}
	}
	return "other"
}

type tally struct {
	Stats
	mttaSum    float64
	responders map[string]bool
	ackers     map[string]bool
}

func newTally(name string) *tally {
	return &tally{Stats: Stats{Team: name, FailureReasons: []string{}}, responders: map[string]bool{}, ackers: map[string]bool{}}
}

func (t *tally) finish() Stats {
	s := t.Stats
	s.Responders, s.Ackers = len(t.responders), len(t.ackers)
	if s.Acknowledged > 0 {
		v := t.mttaSum / float64(s.Acknowledged)
		s.MTTASeconds = &v
	}
	if s.Reviewed > 0 {
		a := round1(100 * float64(s.Acknowledged) / float64(s.Reviewed))
		r := round1(100 * float64(s.Resolved) / float64(s.Reviewed))
		s.PctAcknowledged, s.PctResolved = &a, &r
	}
	sort.Strings(s.FailureReasons)
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func buildReport(d *Drill, now time.Time) *DrillReport {
	r := &DrillReport{GeneratedAt: now, ByType: map[string]int{}, Teams: []Stats{}, Phases: []PhaseRow{}, Failures: []FailureRow{}, Incidents: []IncidentRow{}}
	r.RedBelow, r.AmberBelow = d.Config.RedBelow, d.Config.AmberBelow
	if r.AmberBelow == 0 {
		r.RedBelow, r.AmberBelow = 60, 95
	}
	for _, t := range notifyTypes {
		r.ByType[t] = 0
	}
	all := newTally("All teams")
	teams := map[string]*tally{}
	team := func(id, name string) *tally {
		if teams[id] == nil {
			teams[id] = newTally(name)
		}
		return teams[id]
	}
	for i, id := range d.Config.TeamIDs {
		if i < len(d.Config.TeamNames) {
			team(id, d.Config.TeamNames[i])
		}
	}
	failedEP := func(teamID, teamName string, phase int, ep, reason string) {
		for _, t := range []*tally{all, team(teamID, teamName)} {
			t.FailedEPs++
			t.FailureReasons = append(t.FailureReasons, ep+": "+reason)
		}
		r.Failures = append(r.Failures, FailureRow{Kind: "failed EP", Phase: phase, Team: teamName, EP: ep, Error: reason})
	}
	for _, ep := range d.Plan.EPs {
		if ep.FailReason != "" {
			failedEP(ep.TeamID, ep.TeamName, 0, ep.Name, ep.FailReason)
		}
	}
	for _, p := range d.Phases {
		row := PhaseRow{Number: p.Number, Status: p.Status, EPs: len(p.EPIDs), StartedAt: p.StartedAt, ReviewDue: p.ReviewDueAt, EndedAt: p.EndedAt}
		if p.StartedAt != nil {
			r.PhasesRun++
		}
		for _, it := range p.Items {
			fail := func(kind, msg string) {
				r.Failures = append(r.Failures, FailureRow{Kind: kind, Phase: p.Number, Team: it.TeamName, EP: it.EPName, ServiceID: it.ServiceID, ServiceName: it.ServiceName, Error: msg})
			}
			if it.CreateError != "" {
				failedEP(it.TeamID, it.TeamName, p.Number, it.EPName, it.CreateError)
			}
			if it.GatherError != "" {
				fail("gather", it.GatherError)
			}
			if it.ResolveError != "" {
				fail("resolve", it.ResolveError)
			}
			if it.CleanupError != "" && !it.ServiceDeleted {
				fail("cleanup", it.CleanupError)
				r.CleanupFailures++
			}
			if it.IncidentID == "" {
				continue
			}
			row.Incidents++
			r.EPsRun++
			counted := []*tally{all, team(it.TeamID, it.TeamName)}
			for _, t := range counted {
				t.Incidents++
			}
			ir := IncidentRow{Phase: p.Number, Team: it.TeamName, EP: it.EPName, Service: it.ServiceName, IncidentID: it.IncidentID, URL: it.IncidentURL,
				CreatedAt: it.FiredAt, Notified: []string{}, Acks: []string{}}
			if it.Gathered == nil {
				ir.Status = "not gathered"
				r.Incidents = append(r.Incidents, ir)
				continue
			}
			var in Incident
			_ = json.Unmarshal(it.Gathered.Incident, &in)
			ir.Status = in.Status
			if ir.URL == "" {
				ir.URL = in.HTMLURL
			}
			created := in.CreatedAt
			if created.IsZero() && it.FiredAt != nil {
				created = *it.FiredAt
			}
			if !created.IsZero() {
				ir.CreatedAt = &created
			}
			notified := map[string]map[string]bool{}
			names := map[string]string{}
			var firstAck time.Time
			resolvedBy := ""
			var logs []logEntry
			for _, raw := range it.Gathered.LogEntries {
				var le logEntry
				if json.Unmarshal(raw, &le) == nil {
					logs = append(logs, le)
				}
			}
			sort.SliceStable(logs, func(i, j int) bool { return logs[i].CreatedAt.Before(logs[j].CreatedAt) })
			byUser := func(a *Ref) bool { return a != nil && strings.HasPrefix(a.Type, "user") }
			for _, le := range logs {
				switch le.Type {
				case "notify_log_entry":
					kind := le.Channel.Notification.Type
					if kind == "" {
						kind = le.Channel.Type
					}
					k := notifyType(kind)
					r.Notifications++
					r.ByType[k]++
					ir.Notices++
					if le.User != nil {
						if notified[le.User.ID] == nil {
							notified[le.User.ID] = map[string]bool{}
						}
						notified[le.User.ID][k] = true
						names[le.User.ID] = le.User.Summary
						for _, t := range counted {
							t.responders[le.User.ID] = true
						}
					}
				case "acknowledge_log_entry":
					if !byUser(le.Agent) {
						continue
					}
					if firstAck.IsZero() {
						firstAck = le.CreatedAt
					}
					ir.Acks = append(ir.Acks, le.Agent.Summary+" at "+le.CreatedAt.Format(time.RFC3339))
					for _, t := range counted {
						t.ackers[le.Agent.ID] = true
					}
				case "escalate_log_entry":
					ir.Escalations++
				case "resolve_log_entry":
					if byUser(le.Agent) {
						resolvedBy = le.Agent.Summary
					}
				}
			}
			for _, id := range sortedKeys(notified) {
				ir.Notified = append(ir.Notified, names[id]+" ("+strings.Join(sortedKeys(notified[id]), ", ")+")")
			}
			if !firstAck.IsZero() && !created.IsZero() {
				v := max(0, firstAck.Sub(created).Seconds())
				ir.MTTASeconds = &v
			}
			for _, t := range counted {
				t.Reviewed++
				if ir.MTTASeconds != nil {
					t.Acknowledged++
					t.mttaSum += *ir.MTTASeconds
				}
				if resolvedBy != "" {
					t.Resolved++
				}
			}
			switch {
			case resolvedBy != "":
				ir.ResolvedBy = resolvedBy
			case it.ResolvedByApp:
				ir.ResolvedBy = "app"
			}
			r.Incidents = append(r.Incidents, ir)
		}
		r.Phases = append(r.Phases, row)
	}
	r.Overall = all.finish()
	for _, t := range teams {
		r.Teams = append(r.Teams, t.finish())
	}
	sort.Slice(r.Teams, func(i, j int) bool { return r.Teams[i].Team < r.Teams[j].Team })
	return r
}
