package main

// The drill's success and diagnostic metrics, and their targets.

import (
	"fmt"
	"strings"
	"time"
)

const (
	targetAck    = 95              // % of incidents acknowledged, at least
	targetTimely = 90              // % acknowledged within timelyWindow, at least
	timelyWindow = 5 * time.Minute // also the MTTA target
	levelBuckets = 4               // level 1, 2, 3 and "4 or higher"
)

// ackMethods are how an acknowledgement can be made, in display order.
var ackMethods = []string{"phone", "sms", "mobile app", "web", "other"}

// EPPath is the shape of an escalation policy: what is needed to tell at which
// level an incident was acknowledged and whether every level was tried.
type EPPath struct {
	Delays []int `json:"delays"` // minutes before each level hands on
	Loops  int   `json:"loops"`  // repeats after the first pass
}

func pathOf(ep EscalationPolicy) *EPPath {
	p := &EPPath{Delays: []int{}, Loops: ep.NumLoops}
	for _, r := range ep.Rules {
		p.Delays = append(p.Delays, r.Delay)
	}
	return p
}

// total is how long it takes to run out of people to page; 0 when unknown.
func (p *EPPath) total() time.Duration {
	if p == nil {
		return 0
	}
	sum := 0
	for _, d := range p.Delays {
		sum += d
	}
	return time.Duration(sum*(p.Loops+1)) * time.Minute
}

// level is the level being paged after n escalations.
func (p *EPPath) level(n int) int {
	if p == nil || len(p.Delays) == 0 {
		return n + 1
	}
	return n%len(p.Delays) + 1
}

func ackMethod(channel string) string {
	switch channel {
	case "phone", "sms":
		return channel
	case "mobile":
		return "mobile app"
	case "website":
		return "web"
	}
	return "other"
}

func notifyFailed(status string) bool {
	switch status {
	case "", "success", "pending", "in_progress":
		return false
	}
	return true
}

// MetricRow is one headline or diagnostic metric as shown on the page and in
// the report. Status is "green" (target met), "red" (missed), "amber", "na" or
// empty for a metric without a target.
type MetricRow struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Target string `json:"target"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type ChannelRow struct {
	Channel  string `json:"channel"`
	Sent     int    `json:"sent"`
	Failed   int    `json:"failed"`
	Failures string `json:"failure_statuses"` // "status n"
	Reached  int    `json:"reached"`          // responders with a successful notification
	Acks     int    `json:"acks"`             // first acknowledgements made this way
}

func met(ok bool, denom int) string {
	switch {
	case denom == 0:
		return "na"
	case ok:
		return "green"
	}
	return "red"
}

func share(n, of int) *float64 {
	if of == 0 {
		return nil
	}
	v := pct1(float64(n), float64(of))
	return &v
}

// grade fills the percentages and target results from the counts.
func (s *Stats) grade() {
	s.Coverage = share(s.Tested, s.InScope)
	s.PctTimely = share(s.Timely, s.Reviewed)
	s.PctEffective = share(s.Alternate, s.Escalated)
	if s.PathKnown > 0 {
		// from the answered share, so that one unanswered incident never shows as 0%
		v := round1(100 - pct1(float64(s.PathKnown-s.Unanswered), float64(s.PathKnown)))
		s.PctUnanswered = &v
	}
	mtta := "na"
	if s.MTTASeconds != nil {
		mtta = met(*s.MTTASeconds <= timelyWindow.Seconds(), 1)
	}
	s.Status = map[string]string{
		"coverage":   met(s.Tested == s.InScope, s.InScope),
		"acked":      met(s.Acknowledged*100 >= targetAck*s.Reviewed, s.Reviewed),
		"mtta":       mtta,
		"timely":     met(s.Timely*100 >= targetTimely*s.Reviewed, s.Reviewed),
		"unanswered": met(s.Unanswered == 0, s.PathKnown),
		"effective":  met(s.Alternate == s.Escalated, s.Escalated),
	}
}

func minutesText(s *float64) string {
	if s == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f minutes", *s/60)
}

func successRows(o Stats, phasesLeft int) []MetricRow {
	coverage := fmt.Sprintf("%d of %d in-scope escalation policies had a test incident", o.Tested, o.InScope)
	if phasesLeft > 0 {
		coverage += fmt.Sprintf("; %d phases still to run", phasesLeft)
	}
	unanswered := fmt.Sprintf("%d of %d reviewed incidents", o.Unanswered, o.PathKnown)
	if o.Unfinished > 0 {
		unanswered += fmt.Sprintf("; %d not acknowledged but still escalating at review", o.Unfinished)
	}
	if n := o.Reviewed - o.PathKnown; n > 0 {
		unanswered += fmt.Sprintf("; %d left out because their escalation rules were not recorded (use Rebuild report)", n)
	}
	return []MetricRow{
		{"Drill Coverage", pctText(o.Coverage), "100%", o.Status["coverage"], coverage},
		{"Acknowledgment Rate", pctText(o.PctAcknowledged), fmt.Sprintf("≥%d%%", targetAck), o.Status["acked"],
			ackedDetail(o)},
		{"Mean Time to Acknowledge (MTTA)", minutesText(o.MTTASeconds), "≤5 minutes", o.Status["mtta"], "acknowledged incidents only"},
		{"Timely Acknowledgment Rate", pctText(o.PctTimely), fmt.Sprintf("≥%d%% within 5 minutes", targetTimely), o.Status["timely"],
			fmt.Sprintf("%d of %d reviewed incidents acknowledged within 5 minutes", o.Timely, o.Reviewed)},
		{"Unanswered Escalation Rate", pctText(o.PctUnanswered), "0%", o.Status["unanswered"], unanswered},
	}
}

// ackedDetail explains the acknowledgment count, including the incidents that
// were resolved by a responder without acknowledging first.
func ackedDetail(o Stats) string {
	s := fmt.Sprintf("%d of %d reviewed incidents acknowledged", o.Acknowledged, o.Reviewed)
	if o.ResolvedUnacked > 0 {
		s += fmt.Sprintf(", including %d resolved without acknowledging (listed as such on the Incidents sheet)", o.ResolvedUnacked)
	}
	return s
}

func diagnosticRows(o Stats, channels []ChannelRow) []MetricRow {
	names := []string{"Level 1", "Level 2", "Level 3", "Level 4+"}
	var levels []string
	for i, n := range o.Levels {
		if i == 0 || n > 0 {
			v := fmt.Sprintf("%s: %d", names[i], n)
			if o.Acknowledged > 0 {
				v += fmt.Sprintf(" (%.0f%%)", float64(n)/float64(o.Acknowledged)*100)
			}
			levels = append(levels, v)
		}
	}
	level := MetricRow{"Escalation Level at Acknowledgment", strings.Join(levels, ", "), "Baseline; majority at Level 1", "na", "acknowledged incidents only"}
	if o.Acknowledged > 0 {
		level.Status = "amber"
		if o.Levels[0]*2 > o.Acknowledged {
			level.Status = "green"
		}
	}
	var methods []string
	for _, m := range ackMethods {
		if n := o.Methods[m]; n > 0 {
			methods = append(methods, fmt.Sprintf("%s: %d", m, n))
		}
	}
	method := strings.Join(methods, ", ")
	if method == "" {
		method = "n/a"
	}
	sent, failed := 0, 0
	var bad []string
	for _, c := range channels {
		sent, failed = sent+c.Sent, failed+c.Failed
		if c.Failed > 0 {
			bad = append(bad, fmt.Sprintf("%s: %d of %d failed", c.Channel, c.Failed, c.Sent))
		}
	}
	detail := "no delivery failures"
	if len(bad) > 0 {
		detail = strings.Join(bad, "; ")
	}
	value := "n/a"
	if sent > 0 {
		value = fmt.Sprintf("%d of %d notifications failed", failed, sent)
	}
	return []MetricRow{
		level,
		{"Responder Acknowledgment Method", method, "Baseline", "", "first acknowledgement of each incident"},
		{"Notification Channel Effectiveness", value, "Baseline; identify channel gaps", "", detail},
		{"Escalation Policy Effectiveness", pctText(o.PctEffective), "100%", o.Status["effective"],
			fmt.Sprintf("%d of %d escalated incidents reached a different responder", o.Alternate, o.Escalated)},
	}
}
