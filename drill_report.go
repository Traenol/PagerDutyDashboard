package main

// The cumulative drill report, computed only from saved drill data.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

var notifyTypes = []string{"push", "sms", "phone", "email", "other"}

type Stats struct {
	Team            string   `json:"team"`
	Incidents       int      `json:"incidents"`        // created
	Reviewed        int      `json:"reviewed"`         // with gathered data: the denominator
	Acknowledged    int      `json:"acknowledged"`     // includes ResolvedUnacked
	ResolvedUnacked int      `json:"resolved_unacked"` // answered by resolving, never acknowledged: the resolve counts as the acknowledgement
	Resolved        int      `json:"resolved"`         // by a responder, before review
	MTTASeconds     *float64 `json:"mtta_seconds"`     // nil: n/a
	PctAcknowledged *float64 `json:"pct_acked"`        // nil: n/a
	PctResolved     *float64 `json:"pct_resolved"`     // nil: n/a
	Responders      int      `json:"responders"`       // distinct users notified
	Ackers          int      `json:"ackers"`           // distinct users who acknowledged
	FailedEPs       int      `json:"failed_eps"`       // plan, run-time and creation failures
	FailureReasons  []string `json:"fail_reasons"`     // "EP: reason"

	InScope       int               `json:"in_scope"` // escalation policies in the plan
	Tested        int               `json:"tested"`   // of those, with a test incident
	Coverage      *float64          `json:"coverage"`
	Timely        int               `json:"timely"` // acknowledged within 5 minutes
	PctTimely     *float64          `json:"pct_timely"`
	PathKnown     int               `json:"path_known"` // reviewed, with escalation rules
	Unanswered    int               `json:"unanswered"` // nobody answered and the path ran out
	Unfinished    int               `json:"unfinished"` // nobody answered yet, still escalating
	PctUnanswered *float64          `json:"pct_unanswered"`
	Levels        [levelBuckets]int `json:"levels"` // acknowledgements by escalation level
	Methods       map[string]int    `json:"methods"`
	Escalated     int               `json:"escalated"` // escalated before anyone acknowledged
	Alternate     int               `json:"alternate"` // of those, reached somebody else
	PctEffective  *float64          `json:"pct_effective"`
	Status        map[string]string `json:"status"` // target result by metric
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

// NotifyFailureRow is one notification PagerDuty could not deliver. Error is
// the status PagerDuty recorded on the log entry.
type NotifyFailureRow struct {
	Phase       int        `json:"phase"`
	Team        string     `json:"team"`
	EP          string     `json:"ep"`
	IncidentID  string     `json:"incident_id"`
	IncidentURL string     `json:"incident_url"`
	User        string     `json:"user"`
	UserEmail   string     `json:"user_email"`
	Method      string     `json:"method"` // push, sms, phone or email, with the address when PagerDuty gives one
	Error       string     `json:"error"`
	At          *time.Time `json:"at"`
}

type IncidentRow struct {
	Phase       int        `json:"phase"`
	Team        string     `json:"team"`
	EPID        string     `json:"ep_id"`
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
	Outcome     string     `json:"outcome"`
	Level       int        `json:"level"` // level at acknowledgement; 0 if never
	Method      string     `json:"method"`
	Failed      []string   `json:"failed"` // "name (type: status)"
	// people is what each user did, for the Users sheet of the export
	people map[string]incidentUser
}

type DrillReport struct {
	RedBelow        float64            `json:"red_below"`
	AmberBelow      float64            `json:"amber_below"`
	GeneratedAt     time.Time          `json:"generated_at"`
	Overall         Stats              `json:"overall"`
	PhasesRun       int                `json:"phases_run"`
	EPsRun          int                `json:"eps_run"`
	Notifications   int                `json:"notifications"`
	ByType          map[string]int     `json:"by_type"`
	CleanupFailures int                `json:"cleanup_failures"`
	Teams           []Stats            `json:"teams"`
	Phases          []PhaseRow         `json:"phases"`
	Failures        []FailureRow       `json:"failures"`
	NotifyFailures  []NotifyFailureRow `json:"notify_failures"`
	Incidents       []IncidentRow      `json:"incidents"`
	Success         []MetricRow        `json:"success"`
	Diagnostics     []MetricRow        `json:"diagnostics"`
	Channels        []ChannelRow       `json:"channels"`
}

type logEntry struct {
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	Agent     *Ref      `json:"agent"`
	User      *Ref      `json:"user"`
	Channel   struct {
		Type         string `json:"type"`
		Notification struct {
			Type    string `json:"type"`
			Address string `json:"address"`
			Status  string `json:"status"`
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
	return &tally{Stats: Stats{Team: name, FailureReasons: []string{}, Methods: map[string]int{}}, responders: map[string]bool{}, ackers: map[string]bool{}}
}

func (t *tally) finish() Stats {
	s := t.Stats
	s.Responders, s.Ackers = len(t.responders), len(t.ackers)
	if s.Acknowledged > 0 {
		v := t.mttaSum / float64(s.Acknowledged)
		s.MTTASeconds = &v
	}
	if s.Reviewed > 0 {
		a := pct1(float64(s.Acknowledged), float64(s.Reviewed))
		r := pct1(float64(s.Resolved), float64(s.Reviewed))
		s.PctAcknowledged, s.PctResolved = &a, &r
	}
	s.grade()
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
	r := &DrillReport{GeneratedAt: now, ByType: map[string]int{}, Teams: []Stats{}, Phases: []PhaseRow{}, Failures: []FailureRow{}, NotifyFailures: []NotifyFailureRow{}, Incidents: []IncidentRow{}}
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
	testedEPs := map[string]bool{}
	channels := map[string]*ChannelRow{}
	reached := map[string]map[string]bool{}
	failStatus := map[string]map[string]int{}
	for _, t := range notifyTypes {
		channels[t], reached[t], failStatus[t] = &ChannelRow{Channel: t}, map[string]bool{}, map[string]int{}
	}
	for _, ep := range d.Plan.EPs {
		all.InScope++
		team(ep.TeamID, ep.TeamName).InScope++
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
				t.Incidents++ // every attempt counts, also a policy that ran again
			}
			if !testedEPs[it.EPID] { // coverage counts each policy once
				testedEPs[it.EPID] = true
				for _, t := range counted {
					t.Tested++
				}
			}
			ir := IncidentRow{Phase: p.Number, Team: it.TeamName, EPID: it.EPID, EP: it.EPName, Service: it.ServiceName, IncidentID: it.IncidentID, URL: it.IncidentURL,
				CreatedAt: it.FiredAt, Notified: []string{}, Acks: []string{}, Failed: []string{}}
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
			var firstAck, firstEsc time.Time
			escalations := 0 // before the first acknowledgement
			method := ""
			before, after := map[string]bool{}, map[string]bool{} // notified before and after the first escalation
			ackedAt := map[string]time.Time{}                       // each user's first acknowledgement
			resolvedBy := ""
			resolvedUnacked := false // the first answer was a resolve, not an acknowledgement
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
					status := le.Channel.Notification.Status
					failed := notifyFailed(status)
					channels[k].Sent++
					if failed {
						channels[k].Failed++
						failStatus[k][status]++
						if le.User != nil {
							ir.Failed = append(ir.Failed, le.User.Summary+" ("+k+": "+status+")")
							method := k
							if a := le.Channel.Notification.Address; a != "" {
								method += " (" + a + ")"
							}
							at := le.CreatedAt
							r.NotifyFailures = append(r.NotifyFailures, NotifyFailureRow{Phase: p.Number, Team: it.TeamName, EP: it.EPName, IncidentID: it.IncidentID, IncidentURL: ir.URL,
								User: le.User.Summary, UserEmail: it.Gathered.Users[le.User.ID], Method: method, Error: status, At: &at})
						}
					}
					if le.User != nil {
						if !failed {
							reached[k][le.User.ID] = true
						}
						switch {
						case firstEsc.IsZero() || le.CreatedAt.Before(firstEsc):
							before[le.User.ID] = true
						case !failed:
							after[le.User.ID] = true
						}
					}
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
						method = ackMethod(le.Channel.Type)
					}
					if _, ok := ackedAt[le.Agent.ID]; !ok {
						ackedAt[le.Agent.ID], names[le.Agent.ID] = le.CreatedAt, le.Agent.Summary
					}
					ir.Acks = append(ir.Acks, le.Agent.Summary+" at "+le.CreatedAt.Format(time.RFC3339))
					for _, t := range counted {
						t.ackers[le.Agent.ID] = true
					}
				case "escalate_log_entry":
					ir.Escalations++
					if firstAck.IsZero() {
						escalations++
						if firstEsc.IsZero() {
							firstEsc = le.CreatedAt
						}
					}
				case "resolve_log_entry":
					if byUser(le.Agent) {
						resolvedBy = le.Agent.Summary
						if firstAck.IsZero() {
							// resolving without acknowledging first: the resolve is the acknowledgement
							firstAck, method, resolvedUnacked = le.CreatedAt, ackMethod(le.Channel.Type), true
							ackedAt[le.Agent.ID], names[le.Agent.ID] = le.CreatedAt, le.Agent.Summary
							ir.Acks = append(ir.Acks, le.Agent.Summary+" at "+le.CreatedAt.Format(time.RFC3339)+" (resolved)")
							for _, t := range counted {
								t.ackers[le.Agent.ID] = true
							}
						}
					}
				}
			}
			ir.people = map[string]incidentUser{}
			for id := range notified {
				ir.people[id] = incidentUser{name: names[id], notified: true}
			}
			for id, at := range ackedAt {
				u := ir.people[id]
				u.name = names[id]
				if !created.IsZero() {
					v := max(0, at.Sub(created).Seconds())
					u.seconds = &v
				}
				ir.people[id] = u
			}
			for _, id := range sortedKeys(notified) {
				ir.Notified = append(ir.Notified, names[id]+" ("+strings.Join(sortedKeys(notified[id]), ", ")+")")
			}
			if !firstAck.IsZero() && !created.IsZero() {
				v := max(0, firstAck.Sub(created).Seconds())
				ir.MTTASeconds = &v
			}
			var path *EPPath
			if ep := d.planEP(it.EPID); ep != nil {
				path = ep.Path
			}
			// answered: acknowledged, or resolved by a responder
			answered := ir.MTTASeconds != nil || resolvedBy != ""
			exhausted := path.total() > 0 && it.Gathered.At.Sub(created) >= path.total()
			switch {
			case resolvedUnacked:
				ir.Outcome, ir.Level, ir.Method = "resolved without acknowledgement", path.level(escalations), method
			case ir.MTTASeconds != nil:
				ir.Outcome, ir.Level, ir.Method = "acknowledged", path.level(escalations), method
			case exhausted:
				ir.Outcome = "unanswered"
			case path.total() > 0:
				ir.Outcome = "still escalating at review"
			default:
				ir.Outcome = "not acknowledged"
			}
			alternate := false
			for id := range after {
				alternate = alternate || !before[id]
			}
			if ir.Method != "" {
				// a mobile app acknowledgement answers a push; web has no channel of its own
				k := map[string]string{"phone": "phone", "sms": "sms", "mobile app": "push"}[ir.Method]
				if c := channels[k]; c != nil {
					c.Acks++
				}
			}
			for _, t := range counted {
				t.Reviewed++
				if path.total() > 0 {
					t.PathKnown++
					switch {
					case !answered && exhausted:
						t.Unanswered++
					case !answered:
						t.Unfinished++
					}
				}
				if ir.MTTASeconds != nil {
					if *ir.MTTASeconds <= timelyWindow.Seconds() {
						t.Timely++
					}
					t.Levels[min(ir.Level, levelBuckets)-1]++
					t.Methods[ir.Method]++
				}
				if escalations > 0 {
					t.Escalated++
					if alternate {
						t.Alternate++
					}
				}
				if ir.MTTASeconds != nil {
					t.Acknowledged++
					t.mttaSum += *ir.MTTASeconds
					if resolvedUnacked { // still listed as resolved without acknowledgement
						t.ResolvedUnacked++
					}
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
	r.Channels = []ChannelRow{}
	for _, t := range notifyTypes {
		c := *channels[t]
		c.Reached = len(reached[t])
		var why []string
		for _, s := range sortedKeys(failStatus[t]) {
			why = append(why, fmt.Sprintf("%s %d", s, failStatus[t][s]))
		}
		c.Failures = strings.Join(why, ", ")
		r.Channels = append(r.Channels, c)
	}
	left := 0
	for _, p := range d.Phases {
		if p.Status == PhasePending {
			left++
		}
	}
	r.Success = successRows(r.Overall, left)
	r.Diagnostics = diagnosticRows(r.Overall, r.Channels)
	return r
}
