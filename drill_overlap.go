package main

// Overlaps: someone who would be paged by more than one policy of the same
// phase. A scheduled plan only has them when its time slots leave no other
// way. Each affected policy must be accepted, or removed from the drill, before
// the plan can be approved.

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	overlapL1     = "level 1 on more than one policy"
	overlapMixed  = "level 1 on one policy, higher level on another"
	overlapHigher = "higher levels only"

	reasonRemoved = "removed from the drill: overlap not accepted"
)

type OverlapEP struct {
	EPID     string `json:"ep_id"`
	Name     string `json:"name"`
	TeamID   string `json:"team_id"`
	TeamName string `json:"team_name"`
	Level1   bool   `json:"level1"`
	Accepted bool   `json:"accepted"`
}

type Overlap struct {
	Phase        int         `json:"phase"`
	PlannedStart *time.Time  `json:"planned_start,omitempty"`
	User         UserRef     `json:"user"`
	Kind         string      `json:"kind"`
	EPs          []OverlapEP `json:"eps"`
	Accepted     bool        `json:"accepted"` // every policy involved is accepted
}

func overlapRank(kind string) int {
	switch kind {
	case overlapL1:
		return 0
	case overlapMixed:
		return 1
	}
	return 2
}

// findOverlaps lists the overlaps in the phases that have not run yet.
func findOverlaps(d *Drill) []Overlap {
	out := []Overlap{}
	for _, p := range d.Phases {
		if p.Status != PhasePending {
			continue
		}
		owners := map[string][]*PlanEP{}
		names := map[string]UserRef{}
		var order []string
		for _, id := range p.EPIDs {
			ep := d.planEP(id)
			if ep == nil {
				continue
			}
			for _, u := range ep.Users {
				if owners[u.ID] == nil {
					order = append(order, u.ID)
				}
				owners[u.ID] = append(owners[u.ID], ep)
				names[u.ID] = u
			}
		}
		for _, uid := range order {
			eps := owners[uid]
			if len(eps) < 2 {
				continue
			}
			o := Overlap{Phase: p.Number, PlannedStart: p.PlannedStart, User: names[uid], Accepted: true}
			l1 := 0
			for _, ep := range eps {
				oe := OverlapEP{EPID: ep.EPID, Name: ep.Name, TeamID: ep.TeamID, TeamName: ep.TeamName, Accepted: ep.OverlapAccepted}
				for _, u := range ep.Primary {
					oe.Level1 = oe.Level1 || u.ID == uid
				}
				if oe.Level1 {
					l1++
				}
				o.Accepted = o.Accepted && oe.Accepted
				o.EPs = append(o.EPs, oe)
			}
			switch {
			case l1 >= 2:
				o.Kind = overlapL1
			case l1 == 1:
				o.Kind = overlapMixed
			default:
				o.Kind = overlapHigher
			}
			out = append(out, o)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Phase != b.Phase {
			return a.Phase < b.Phase
		}
		if overlapRank(a.Kind) != overlapRank(b.Kind) {
			return overlapRank(a.Kind) < overlapRank(b.Kind)
		}
		return a.User.Name+a.User.ID < b.User.Name+b.User.ID
	})
	return out
}

func unaccepted(os []Overlap) int {
	n := 0
	for _, o := range os {
		if !o.Accepted {
			n++
		}
	}
	return n
}

// overlapSummary describes the overlaps of a plan in one sentence.
func overlapSummary(os []Overlap) string {
	if len(os) == 0 {
		return ""
	}
	n := map[string]int{}
	for _, o := range os {
		n[o.Kind]++
	}
	who := fmt.Sprintf("%d people", len(os))
	if len(os) == 1 {
		who = "1 person"
	}
	return fmt.Sprintf("%s would be paged by more than one policy in the same phase, because the schedule has no arrangement without it: %d at level 1 on more than one policy, %d at level 1 and a higher level, %d at higher levels only. %d still need a decision.",
		who, n[overlapL1], n[overlapMixed], n[overlapHigher], unaccepted(os))
}

// renumber drops empty unrun phases and numbers the phases in order.
func renumber(d *Drill) {
	var kept []*Phase
	for _, p := range d.Phases {
		if p.Status == PhasePending && len(p.EPIDs) == 0 {
			continue
		}
		kept = append(kept, p)
	}
	for i, p := range kept {
		p.Number = i + 1
		if p.Status == PhasePending {
			for _, id := range p.EPIDs {
				if ep := d.planEP(id); ep != nil {
					ep.Phase = p.Number
				}
			}
		}
	}
	d.Phases = kept
}

// SetOverlap records a decision on policies involved in overlaps: "accept",
// "undo" (take back an acceptance) or "remove" (leave them out of the drill).
func (e *Engine) SetOverlap(action string, ids []string) (err error) {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	defer func() {
		if err != nil {
			e.audit(d, 0, e.actor, "overlap "+action, strings.Join(ids, ", "), err, "")
		}
	}()
	if action != "accept" && action != "undo" && action != "remove" {
		return fmt.Errorf("unknown overlap action %q", action)
	}
	if d.Status != StatusAwaiting {
		return fmt.Errorf("overlaps can only be decided before the plan is approved (the drill is %s)", d.Status)
	}
	if len(ids) == 0 {
		return errors.New("no escalation policies given")
	}
	involved := map[string]bool{}
	for _, o := range d.Plan.Overlaps {
		for _, oe := range o.EPs {
			involved[oe.EPID] = true
		}
	}
	var eps []*PlanEP
	for _, id := range cleanList(ids) {
		ep := d.planEP(id)
		if ep == nil || ep.FailReason != "" || !involved[id] {
			return fmt.Errorf("escalation policy %s is not part of an overlap in this plan", id)
		}
		eps = append(eps, ep)
	}
	err = e.update(d, func() {
		for _, ep := range eps {
			switch action {
			case "accept":
				ep.OverlapAccepted = true
			case "undo":
				ep.OverlapAccepted = false
			case "remove":
				for _, p := range d.Phases {
					if p.Number == ep.Phase && p.Status == PhasePending {
						kept := []string{}
						for _, id := range p.EPIDs {
							if id != ep.EPID {
								kept = append(kept, id)
							}
						}
						p.EPIDs = kept
					}
				}
				ep.FailReason, ep.Phase, ep.OverlapAccepted = reasonRemoved, 0, false
			}
		}
		renumber(d)
		d.Plan.Overlaps = findOverlaps(d)
		d.Report = buildReport(d, e.now())
	})
	if err != nil {
		return err
	}
	for _, ep := range eps {
		e.audit(d, 0, e.actor, "overlap "+action, ep.Name, nil, ep.TeamName)
	}
	return nil
}
