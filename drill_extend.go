package main

// Extending an ended drill with more phases, and removing policies that have
// fallen out of scope. Both keep working on the same drill, so the report keeps
// counting everything that was run.

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const reasonOutOfScope = "escalation policy no longer exists for the selected teams"

// beginFor locks the drill with the given ID: the active drill, or an ended one
// while no drill is active. An empty ID means the active drill.
func (e *Engine) beginFor(id string) (*Drill, func(), error) {
	if !e.op.TryLock() {
		return nil, nil, errBusy
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	active := e.activeLocked()
	var d *Drill
	switch {
	case id == "" || (active != nil && active.ID == id):
		d = active
	case active != nil:
		e.op.Unlock()
		return nil, nil, errors.New("another drill is active: end it first")
	default:
		d = e.findLocked(id)
	}
	if d == nil {
		e.op.Unlock()
		return nil, nil, errors.New("there is no such drill")
	}
	return d, e.op.Unlock, nil
}

// started reports whether the phase was ever started (an ended drill marks the
// phases that never ran as cancelled).
func (p *Phase) started() bool { return p.StartedAt != nil }

// testedEP reports whether an incident was ever created for the policy.
func testedEP(d *Drill, epID string) bool {
	for _, p := range d.Phases {
		for _, it := range p.Items {
			if it.EPID == epID && (it.IncidentID != "" || it.IncidentIntent) {
				return true
			}
		}
	}
	return false
}

// AddPhases reopens the ended drill id with new phases for the chosen policies.
// The earlier phases and their results stay; policies that run again add a
// second incident to the numbers. Phases that never ran are replaced, and
// policies of those that are not chosen are left out. The drill then needs
// approval again, like a new plan. schedule, when given, sets the time slots
// for the new phases (a mode of "" means any time).
func (e *Engine) AddPhases(ctx context.Context, id string, epIDs []string, schedule *Schedule) (err error) {
	d, done, err := e.beginFor(id)
	if err != nil {
		return err
	}
	defer done()
	defer func() { e.audit(d, 0, e.actor, "add phases", "", err, "") }()
	if d.Status != StatusEnded {
		return fmt.Errorf("phases can only be added to an ended drill (this one is %s)", d.Status)
	}
	epIDs = cleanList(epIDs)
	if len(epIDs) == 0 {
		return errors.New("choose at least one escalation policy")
	}
	sel := map[string]bool{}
	for _, id := range epIDs {
		if d.planEP(id) == nil {
			return fmt.Errorf("escalation policy %s is not part of this drill", id)
		}
		sel[id] = true
	}
	c, err := e.client()
	if err != nil {
		return err
	}
	cfg := d.Config
	cfg.PhaseCount = 0 // as many phases as the chosen policies need
	if schedule != nil {
		if cfg.Schedule, err = e.withSchedule(schedule); err != nil {
			return err
		}
	}
	fresh, all, err := e.planEPs(ctx, c, &cfg)
	if err != nil {
		return err
	}
	byID := map[string]*PlanEP{}
	for _, ep := range fresh {
		byID[ep.EPID] = ep
	}
	var ran []*Phase
	unrun := map[string]bool{}
	for _, p := range d.Phases {
		if p.started() {
			ran = append(ran, p)
			continue
		}
		for _, id := range p.EPIDs {
			unrun[id] = true
		}
	}
	var keep, todo []*PlanEP
	for _, old := range d.Plan.EPs {
		if sel[old.EPID] {
			ep := byID[old.EPID]
			if ep == nil {
				return fmt.Errorf("%s is no longer in scope for the selected teams: check the scope and leave it out", old.Name)
			}
			todo = append(todo, ep)
			continue
		}
		cp := *old
		if unrun[old.EPID] && cp.FailReason == "" {
			cp.FailReason, cp.Phase = reasonLeftOut, 0
		}
		keep = append(keep, &cp)
	}
	var paged []*PlanEP // policies that ran and are not run again: their responders count as reached
	for _, p := range ran {
		for _, id := range p.EPIDs {
			if ep := d.planEP(id); ep != nil && !sel[id] {
				paged = append(paged, ep)
			}
		}
	}
	plan := Plan{Seed: newSeed(), CreatedAt: e.now(), Changes: d.Plan.Changes}
	phases, err := e.assign(ctx, c, &cfg, &plan, todo, paged, all, ran, len(ran)+1)
	if err != nil {
		return err
	}
	if err := checkNames(ctx, c, todo); err != nil {
		return err
	}
	plan.EPs = append(keep, todo...)
	err = e.update(d, func() {
		d.Plan, d.Config = plan, cfg
		d.Status, d.Error, d.Ending = StatusAwaiting, "", ""
		d.EndedAt, d.EndNote = nil, ""
		d.Phases = append(ran, phases...)
		d.Plan.Overlaps = findOverlaps(d)
		d.Report = buildReport(d, e.now())
	})
	if err == nil {
		e.audit(d, 0, e.actor, "drill reopened", "", nil, fmt.Sprintf("%d escalation policies in %d new phases", len(todo), len(phases)))
	}
	return err
}

// ScopeRow is one policy found to have fallen out of scope.
type ScopeRow struct {
	EPID  string `json:"ep_id"`
	Name  string `json:"name"`
	Team  string `json:"team"`
	Phase int    `json:"phase"` // the phase it is planned in or ran in; 0 if none
	Why   string `json:"why"`
}

// ScopeResult lists the policies no longer in the selected teams. Remove ones
// were never tested and are dropped from the plan and from coverage; Keep ones
// were tested while they were in scope, so their results stay.
type ScopeResult struct {
	Remove  []ScopeRow `json:"remove"`
	Keep    []ScopeRow `json:"keep"`
	Applied bool       `json:"applied"`
}

// CheckScope reads the selected teams again (read-only) and finds the policies
// of the drill that are no longer in them. With apply, the untested ones are
// removed: they are no longer paged and no longer count towards coverage. It
// works on an ended drill, or on one that is awaiting approval or approved with
// no phase running; removing a policy from an unrun phase of an approved plan
// returns it to awaiting approval.
func (e *Engine) CheckScope(ctx context.Context, id string, apply bool) (res *ScopeResult, err error) {
	d, done, err := e.beginFor(id)
	if err != nil {
		return nil, err
	}
	defer done()
	defer func() {
		if err != nil {
			e.audit(d, 0, e.actor, "scope check", "", err, "")
		}
	}()
	if e.phaseRunning(d) {
		return nil, errors.New("a phase is running (or the drill is ending): check the scope between phases")
	}
	if d.Status != StatusEnded && d.Status != StatusApproved && d.Status != StatusAwaiting {
		return nil, fmt.Errorf("the scope cannot be checked while the drill is %s", d.Status)
	}
	c, err := e.client()
	if err != nil {
		return nil, err
	}
	cfg := d.Config
	fresh, _, err := e.planEPs(ctx, c, &cfg)
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, ep := range fresh {
		in[ep.EPID] = true
	}
	res = &ScopeResult{Remove: []ScopeRow{}, Keep: []ScopeRow{}}
	gone := map[string]bool{}
	reapprove := false
	for _, ep := range d.Plan.EPs {
		if in[ep.EPID] {
			continue
		}
		row := ScopeRow{EPID: ep.EPID, Name: ep.Name, Team: ep.TeamName, Phase: ep.Phase}
		if testedEP(d, ep.EPID) {
			row.Why = "tested while in scope: its results stay"
			res.Keep = append(res.Keep, row)
			continue
		}
		row.Why = "never tested: removed from the plan and from coverage"
		res.Remove = append(res.Remove, row)
		gone[ep.EPID] = true
		for _, p := range d.Phases {
			if p.Status == PhasePending && p.Number == ep.Phase {
				reapprove = true
			}
		}
	}
	if !apply || len(gone) == 0 {
		return res, nil
	}
	err = e.update(d, func() {
		var eps []*PlanEP
		for _, ep := range d.Plan.EPs {
			if !gone[ep.EPID] {
				eps = append(eps, ep)
			}
		}
		d.Plan.EPs = eps
		for _, p := range d.Phases {
			var ids []string
			for _, id := range p.EPIDs {
				if !gone[id] {
					ids = append(ids, id)
				}
			}
			p.EPIDs = ids
			if p.started() {
				var items []*Item
				for _, it := range p.Items {
					if !gone[it.EPID] {
						items = append(items, it)
					}
				}
				p.Items = items
			}
		}
		if d.Status != StatusEnded {
			renumber(d)
			if reapprove {
				d.Plan.Seed, d.Plan.ApprovedAt, d.Status = newSeed(), nil, StatusAwaiting
				for _, ep := range d.Plan.EPs {
					ep.OverlapAccepted = false
				}
			}
			d.Plan.Overlaps = findOverlaps(d)
		}
		d.Report = buildReport(d, e.now())
	})
	if err != nil {
		return nil, err
	}
	res.Applied = true
	names := make([]string, 0, len(res.Remove))
	for _, r := range res.Remove {
		names = append(names, r.Name)
	}
	e.audit(d, 0, e.actor, "scope check", "", nil, fmt.Sprintf("removed %d: %s", len(names), strings.Join(names, ", ")))
	return res, nil
}
