package main

// Moving a policy between the phases that have not run: out of the next phase
// and into a later one, or out of the drill altogether and back into a phase.
// The change returns the plan to "awaiting approval", as a re-plan does, so
// that what is paged is always what was approved.

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const reasonLeftOut = "left out of the drill by the operator"

// MoveEP moves the policy epID to phase to, which must not have run. to == 0
// leaves it out of the drill. A policy that was left out can be moved into a
// phase again; one that failed in planning cannot.
func (e *Engine) MoveEP(ctx context.Context, epID string, to int) (err error) {
	d, done, err := e.begin()
	if err != nil {
		return err
	}
	defer done()
	target := "left out"
	if to > 0 {
		target = fmt.Sprintf("phase %d", to)
	}
	name := epID
	defer func() {
		if err != nil {
			e.audit(d, 0, e.actor, "move ep", name, err, "to "+target)
		}
	}()
	if e.phaseRunning(d) {
		return errors.New("a phase is running (or the drill is ending): change the plan between phases")
	}
	if d.Status != StatusApproved && d.Status != StatusAwaiting {
		return fmt.Errorf("the plan cannot be changed while the drill is %s", d.Status)
	}
	ep := d.planEP(epID)
	if ep == nil {
		return errors.New("that escalation policy is not in this drill's plan")
	}
	name = ep.Name
	var from *Phase
	switch {
	case ep.FailReason == reasonLeftOut:
		if to == 0 {
			return errors.New("it is already left out of the drill")
		}
	case ep.FailReason != "":
		return fmt.Errorf("%s cannot be added to a phase: %s", ep.Name, ep.FailReason)
	default:
		for _, p := range d.Phases {
			if p.Number == ep.Phase {
				from = p
			}
		}
		if from == nil || from.Status != PhasePending {
			return fmt.Errorf("%s is in a phase that has already started", ep.Name)
		}
		if from.Number == to {
			return errors.New("it is already in that phase")
		}
	}
	var dest *Phase
	var users, primary []UserRef
	if to > 0 {
		for _, p := range d.Phases {
			if p.Number == to {
				dest = p
			}
		}
		if dest == nil || dest.Status != PhasePending {
			return fmt.Errorf("phase %d does not exist or has already started", to)
		}
		if dest.StartBy != nil && !e.now().Before(*dest.StartBy) {
			return fmt.Errorf("phase %d had to start by %s: re-plan the remaining phases", to, stamp(dest.StartBy))
		}
		// never above what the plan already allows in one phase
		limit := d.Config.size(e.size)
		for _, p := range d.Phases {
			limit = max(limit, len(p.EPIDs))
		}
		if len(dest.EPIDs) >= limit {
			return fmt.Errorf("phase %d already has %d policies, the most allowed: move one out first", to, len(dest.EPIDs))
		}
		if users, primary, err = e.onCallFor(ctx, d, ep, dest); err != nil {
			return err
		}
	}
	err = e.update(d, func() {
		if from != nil {
			kept := []string{}
			for _, id := range from.EPIDs {
				if id != ep.EPID {
					kept = append(kept, id)
				}
			}
			from.EPIDs = kept
		}
		ep.OverlapAccepted = false
		if dest != nil {
			dest.EPIDs = append(dest.EPIDs, ep.EPID)
			ep.FailReason, ep.Users, ep.Primary = "", users, primary
			ep.Phase = dest.Number
		} else {
			ep.FailReason, ep.Phase, ep.Users, ep.Primary = reasonLeftOut, 0, nil, nil
		}
		renumber(d) // an emptied phase is dropped, and the later ones move up
		d.Plan.Seed, d.Plan.ApprovedAt, d.Status, d.Error = newSeed(), nil, StatusAwaiting, ""
		d.Plan.Overlaps = findOverlaps(d)
		d.Report = buildReport(d, e.now())
	})
	if err == nil {
		detail := "from phase 0 (left out)"
		if from != nil {
			detail = fmt.Sprintf("from phase %d", from.Number)
		}
		e.audit(d, 0, e.actor, "move ep", ep.Name, nil, fmt.Sprintf("%s to %s; plan needs approval again", detail, target))
	}
	return err
}

// onCallFor reads who is on call for ep when dest runs: in its time slot for a
// scheduled drill, otherwise over the coming review window. It fails if nobody is.
func (e *Engine) onCallFor(ctx context.Context, d *Drill, ep *PlanEP, dest *Phase) (all, primary []UserRef, err error) {
	c, err := e.client()
	if err != nil {
		return nil, nil, err
	}
	pols, err := policies(ctx, c, []string{ep.TeamID})
	if err != nil {
		return nil, nil, err
	}
	var pol []EscalationPolicy
	for _, p := range pols {
		if p.ID == ep.EPID {
			pol = append(pol, p)
		}
	}
	if len(pol) == 0 {
		return nil, nil, fmt.Errorf("%s no longer exists in PagerDuty for its team", ep.Name)
	}
	if d.Config.Schedule != nil && dest.PlannedStart != nil && dest.StartBy != nil {
		s := slot{*dest.PlannedStart, *dest.StartBy}
		spans, err := e.onCallSpans(ctx, c, pol, s.start, s.end())
		if err != nil {
			return nil, nil, err
		}
		all, primary = usersBetween(spans[ep.EPID], s.start, s.end())
	} else {
		a, p, err := e.onCalls(ctx, c, pol)
		if err != nil {
			return nil, nil, err
		}
		all, primary = a[ep.EPID], p[ep.EPID]
	}
	if len(all) == 0 {
		when := "in the coming review window"
		if dest.PlannedStart != nil {
			when = "in phase " + fmt.Sprint(dest.Number) + "'s time slot (" + dest.PlannedStart.Format(time.RFC822) + ")"
		}
		return nil, nil, fmt.Errorf("nobody is on call for %s %s", ep.Name, when)
	}
	return all, primary, nil
}
