package main

// A mock drill: the real plan, scripted responses, and the real report code.
// Nothing is created or paged. The expected results are worked out from the
// script, separately from buildReport, so the report can be checked.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type Simulation struct {
	Script []SimIncident `json:"script"`
	Checks []SimCheck    `json:"checks"`
}

type SimIncident struct {
	Team     string `json:"team"`
	EP       string `json:"ep"`
	Scenario string `json:"scenario"`
	Expected string `json:"expected"`
}

type SimCheck struct {
	Metric   string `json:"metric"`
	Expected string `json:"expected"`
	Reported string `json:"reported"`
	Match    bool   `json:"match"`
}

const (
	simOnTime     = "acknowledged at level 1 in time"
	simLate       = "acknowledged late"
	simLevel2     = "escalated, acknowledged at level 2"
	simLevel3     = "escalated, acknowledged at level 3"
	simSamePerson = "escalated back to the same person, who acknowledged"
	simUnanswered = "nobody answered"
	simDelivery   = "push and SMS failed, acknowledged by phone"
	simResolved   = "resolved without acknowledging"
	simNotCreated = "test incident could not be created"
)

// simScript is repeated over the drill's policies. The first few cover every
// case, so that even a small drill shows them.
var simScript = []string{simOnTime, simLevel2, simLate, simUnanswered, simDelivery, simResolved, simOnTime, simLevel3, simOnTime, simNotCreated,
	simOnTime, simOnTime, simSamePerson, simOnTime, simOnTime, simOnTime, simOnTime, simOnTime, simOnTime, simOnTime}

// simulate runs every phase of d with invented responses and builds its report.
func simulate(d *Drill, now time.Time) {
	sim := &Simulation{Script: []SimIncident{}}
	var (
		tested, acked, resolvedUnacked, timely, known, unanswered, unfinished, escalated, alternate, sent, failed, n int
		ackSum                                                                                                       time.Duration
		levels                                                                                                       [levelBuckets]int
		methods                                                                                                      = map[string]int{}
		emails                                                                                                       = map[string]string{}
		people                                                                                                       = map[string]string{}
	)
	// responders are placeholders: no real person is shown answering or not
	person := func(epID string, level int) Ref {
		id := fmt.Sprintf("sim-%s-%d", epID, level)
		if people[id] == "" {
			people[id] = fmt.Sprintf("Responder %03d", len(people)+1)
			emails[id] = fmt.Sprintf("responder-%03d@example.invalid", len(people))
		}
		return Ref{ID: id, Type: "user_reference", Summary: people[id]}
	}
	for pi, p := range d.Phases {
		start := now.Add(time.Duration(pi) * slotStep).Truncate(time.Second)
		if p.PlannedStart != nil {
			start = *p.PlannedStart
		}
		due, ended := start.Add(slotRun), start.Add(slotRun+time.Minute)
		p.StartedAt, p.ReviewDueAt, p.EndedAt, p.Status = &start, &due, &ended, PhaseDone
		p.Gathered, p.Reported, p.Resolved, p.Cleaned = true, true, true, true
		p.Items = []*Item{}
		for _, id := range p.EPIDs {
			ep := d.planEP(id)
			if ep.Path.total() == 0 {
				ep.Path = &EPPath{Delays: []int{30}}
			}
			scenario := simScript[n%len(simScript)]
			method := ackMethods[n%4] // phone, sms, mobile app, web
			n++
			it := &Item{EPID: ep.EPID, EPName: ep.Name, TeamID: ep.TeamID, TeamName: ep.TeamName, ServiceName: ep.ServiceName, GatherDone: true}
			p.Items = append(p.Items, it)
			note := func(s, expected string) {
				sim.Script = append(sim.Script, SimIncident{ep.TeamName, ep.Name, s, expected})
			}
			if scenario == simNotCreated {
				it.CreateError = "simulated: the temporary service could not be created"
				note(scenario, "not tested: lowers Drill Coverage and counts as a failed policy")
				continue
			}
			tested++
			it.IncidentID, it.ServiceDeleted, it.ResolveDone, it.ResolvedByApp = fmt.Sprintf("SIM-%03d", n), true, true, true
			it.FiredAt = &start

			delays := ep.Path.Delays
			// when escalation number k happens
			escAt := func(k int) time.Duration {
				sum := 0
				for i := 0; i < k; i++ {
					sum += delays[i%len(delays)]
				}
				return time.Duration(sum) * time.Minute
			}
			// an acknowledgement want minutes into a level comes before it hands on
			within := func(level, want int) time.Duration {
				return escAt(level-1) + time.Duration(max(1, min(want, delays[level-1]-1)))*time.Minute
			}
			level, ackAt := 1, within(1, 1+n%4)
			switch scenario {
			case simLate:
				ackAt = within(1, 8)
				if ackAt <= timelyWindow && len(delays) > 1 {
					level, ackAt = 2, within(2, 2)
				}
			case simLevel2, simSamePerson:
				if len(delays) > 1 {
					level, ackAt = 2, within(2, 2)
				}
			case simLevel3:
				level = min(3, len(delays))
				ackAt = within(level, 2)
			case simDelivery:
				method, ackAt = "phone", within(1, 3)
			}
			if level == 1 && scenario != simOnTime && scenario != simDelivery && scenario != simUnanswered && scenario != simLate && scenario != simResolved {
				scenario += " (this policy has one level, so level 1 answered)"
			}
			same := strings.HasPrefix(scenario, simSamePerson)
			who := func(l int) Ref { // the person paged at level l
				if same {
					l = 1
				}
				return person(ep.EPID, (l-1)%len(delays)+1)
			}

			var logs []json.RawMessage
			entry := func(typ string, at time.Duration, fields map[string]any) {
				fields["type"], fields["created_at"] = typ, start.Add(at)
				b, _ := json.Marshal(fields)
				logs = append(logs, b)
			}
			page := func(l int, at time.Duration, kind, status string) {
				entry("notify_log_entry", at, map[string]any{"user": who(l),
					"channel": map[string]any{"type": "auto", "notification": map[string]any{"type": kind, "status": status}}})
				sent++
				if status != "success" {
					failed++
				}
			}
			pageAll := func(l int, at time.Duration) {
				status := "success"
				if scenario == simDelivery {
					status = "address_not_allowed"
				}
				page(l, at, "ios_push_notification", status)
				page(l, at, "sms", status)
				page(l, at+time.Minute/2, "phone", "success")
			}
			pageAll(1, 0)
			// escalations that happen before anyone answers
			last := len(delays)*(ep.Path.Loops+1) - 1
			if scenario != simUnanswered {
				last = level - 1
			}
			ups := 0
			for k := 1; k <= last && escAt(k) < slotRun; k++ {
				entry("escalate_log_entry", escAt(k), map[string]any{})
				pageAll(k+1, escAt(k)+time.Second)
				ups++
			}
			status := "triggered"
			known++
			expected := ""
			if scenario == simUnanswered {
				if ep.Path.total() <= slotRun {
					unanswered++
					expected = "unanswered"
				} else {
					unfinished++
					expected = "still escalating at review"
				}
			} else {
				status = "acknowledged"
				agent := who(level)
				channel := map[string]string{"phone": "phone", "sms": "sms", "mobile app": "mobile", "web": "website"}[method]
				if scenario == simResolved {
					// the responder resolves it from the web without acknowledging: the resolve is the answer
					status, method, channel = "resolved", "web", "website"
					entry("resolve_log_entry", ackAt, map[string]any{"agent": agent, "channel": map[string]any{"type": channel}})
					resolvedUnacked++
				} else {
					entry("acknowledge_log_entry", ackAt, map[string]any{"agent": agent, "channel": map[string]any{"type": channel}})
				}
				acked++
				ackSum += ackAt
				levels[min(level, levelBuckets)-1]++
				methods[method]++
				in := "late"
				if ackAt <= timelyWindow {
					timely++
					in = "in time"
				}
				expected = fmt.Sprintf("acknowledged after %d minutes (%s), level %d, by %s", int(ackAt.Minutes()), in, level, method)
				if scenario == simResolved {
					expected = fmt.Sprintf("resolved after %d minutes (%s) without acknowledging: counted as the acknowledgement, level %d, web; listed as resolved without acknowledgement", int(ackAt.Minutes()), in, level)
				}
			}
			if ups > 0 {
				escalated++
				// somebody else is paged only if there is a second level to hand to
				if !same && len(delays) > 1 {
					alternate++
				}
			}
			note(scenario, expected)
			incident, _ := json.Marshal(Incident{ID: it.IncidentID, Status: status, CreatedAt: start})
			it.IncidentStatus = "resolved"
			it.Gathered = &Gathered{At: due, Incident: incident, LogEntries: logs, Users: emails}
		}
	}
	d.Status, d.Simulation = "simulated", sim
	d.Plan.Overlaps = nil
	d.Report = buildReport(d, now)

	o := d.Report.Overall
	check := func(metric, expected, reported string) {
		sim.Checks = append(sim.Checks, SimCheck{metric, expected, reported, expected == reported})
	}
	ratio := func(a, b int) string { return fmt.Sprintf("%d of %d", a, b) }
	mean := func(sum float64, n int) string {
		if n == 0 {
			return "n/a"
		}
		v := sum / float64(n)
		return minutesText(&v)
	}
	check("Policies tested (Drill Coverage)", ratio(tested, len(d.Plan.EPs)), ratio(o.Tested, o.InScope))
	check("Incidents acknowledged", ratio(acked, tested), ratio(o.Acknowledged, o.Reviewed))
	check("Mean time to acknowledge", mean(ackSum.Seconds(), acked), minutesText(o.MTTASeconds))
	check("Resolved without acknowledging", fmt.Sprint(resolvedUnacked), fmt.Sprint(o.ResolvedUnacked))
	check("Acknowledged within 5 minutes", ratio(timely, tested), ratio(o.Timely, o.Reviewed))
	check("Unanswered after every level", ratio(unanswered, known), ratio(o.Unanswered, o.PathKnown))
	check("Still escalating at review", fmt.Sprint(unfinished), fmt.Sprint(o.Unfinished))
	check("Acknowledged by level (1, 2, 3, 4+)", fmt.Sprint(levels), fmt.Sprint(o.Levels))
	check("Acknowledgment methods", fmt.Sprint(methods), fmt.Sprint(o.Methods))
	got, bad := 0, 0
	for _, c := range d.Report.Channels {
		got, bad = got+c.Sent, bad+c.Failed
	}
	check("Notifications failed", ratio(failed, sent), ratio(bad, got))
	check("Notification failures listed", fmt.Sprint(failed), fmt.Sprint(len(d.Report.NotifyFailures)))
	check("Escalations that reached somebody else", ratio(alternate, escalated), ratio(o.Alternate, o.Escalated))
}
