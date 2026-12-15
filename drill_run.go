package main

// The phase runner. Every step records what it is about to do before calling
// PagerDuty and what happened after, so it can continue from the saved state
// without repeating work.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// startRunner starts the runner for d, or wakes it if it is already going.
func (e *Engine) startRunner(d *Drill) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return
	}
	if e.running != nil {
		select {
		case e.wake <- struct{}{}:
		default:
		}
		return
	}
	done := make(chan struct{})
	e.running = done
	go e.run(d, done)
}

func (e *Engine) stopping() bool {
	select {
	case <-e.stop:
		return true
	default:
		return false
	}
}

// sleep waits for d, a wake-up or a stop.
func (e *Engine) sleep(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-e.wake:
	case <-e.stop:
	}
}

func (e *Engine) run(d *Drill, done chan struct{}) {
	defer close(done)
	for {
		e.mu.Lock()
		p, ending := d.runningPhase(), d.Ending
		// decide to exit under the lock so startRunner cannot miss it
		if e.stopped || (p == nil && ending == "") {
			e.running = nil
			e.mu.Unlock()
			return
		}
		var status string
		if p != nil {
			status = p.Status
		}
		e.mu.Unlock()

		var err error
		c, cerr := e.client()
		switch {
		case cerr != nil:
			err = cerr
		case p == nil:
			err = e.finishEnd(c, d)
		case ending == EndCancel && status != PhaseReviewing:
			err = e.cancelPhase(c, d, p)
		case status == PhaseCreating:
			err = e.create(c, d, p)
		case status == PhaseWaiting:
			err = e.waitPhase(c, d, p)
		case status == PhaseReviewing:
			err = e.review(c, d, p)
		}
		if err != nil && !e.stopping() {
			e.mu.Lock()
			d.Error = err.Error()
			e.mu.Unlock()
			e.audit(d, 0, actorApp, "runner error", "", err, "will retry")
			e.sleep(e.retry)
		}
	}
}

func marker(drillID, epID string) string { return "pd-drill:" + drillID + ":" + epID }

func incidentKey(drillID, epID string) string { return "drill-" + drillID + "-" + epID }

// findOwnService looks for a service this drill created for an item but did not
// record, identified by the marker in its description.
func findOwnService(ctx context.Context, c *Client, d *Drill, it *Item) (*DrillService, error) {
	svcs, err := c.findServices(ctx, it.ServiceName)
	if err != nil {
		return nil, err
	}
	for i, s := range svcs {
		if s.Name == it.ServiceName && strings.HasSuffix(s.Description, marker(d.ID, it.EPID)) {
			return &svcs[i], nil
		}
	}
	return nil, nil
}

func findOwnIncident(ctx context.Context, c *Client, d *Drill, it *Item) (*Incident, error) {
	incs, err := c.serviceIncidents(ctx, []string{it.ServiceID})
	if err != nil {
		return nil, err
	}
	for i, in := range incs {
		if in.IncidentKey == incidentKey(d.ID, it.EPID) {
			return &incs[i], nil
		}
	}
	return nil, nil
}

func (e *Engine) ending(d *Drill) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return d.Ending
}

func (e *Engine) failCreate(d *Drill, p *Phase, it *Item, action string, cause error) error {
	e.audit(d, p.Number, actorApp, action, it.EPName, cause, "")
	return e.update(d, func() { it.CreateError = action + ": " + cause.Error() })
}

func (e *Engine) createService(ctx context.Context, c *Client, d *Drill, p *Phase, it *Item) error {
	if it.ServiceIntent {
		s, err := findOwnService(ctx, c, d, it)
		if err != nil {
			return err // unknown whether it exists: try again later
		}
		if s != nil {
			return e.update(d, func() { it.ServiceID, it.ServiceURL = s.ID, s.HTMLURL })
		}
	} else if err := e.update(d, func() { it.ServiceIntent = true }); err != nil {
		return err
	}
	desc := "Temporary responder drill service. No action on production. " + marker(d.ID, it.EPID)
	s, err := c.createService(ctx, it.ServiceName, desc, it.EPID)
	if err != nil {
		// the call may have succeeded without us seeing the response
		found, ferr := findOwnService(ctx, c, d, it)
		if ferr != nil || found == nil {
			return e.failCreate(d, p, it, "create service", err)
		}
		s = *found
	}
	if err := e.update(d, func() { it.ServiceID, it.ServiceURL = s.ID, s.HTMLURL }); err != nil {
		return err
	}
	e.audit(d, p.Number, actorApp, "create service", it.ServiceName, nil, s.ID)
	hasTeam := false
	for _, t := range s.Teams {
		hasTeam = hasTeam || t.ID == it.TeamID
	}
	if !hasTeam {
		e.audit(d, p.Number, actorApp, "service team check", it.ServiceName, errors.New("PagerDuty did not associate the service with the escalation policy's team"), "")
	}
	return nil
}

func incidentBody(d *Drill, it *Item) string {
	return fmt.Sprintf(`This is a RESPONDER DRILL. Nothing is wrong and no action on production is needed.

It checks that the on-call responders for the escalation policy %q can be reached.

How to respond:
1. Acknowledge this incident.
2. Resolve it.
Do NOT open a ServiceNow ticket.

Drill %s`, it.EPName, d.ID)
}

func (e *Engine) createIncident(ctx context.Context, c *Client, d *Drill, p *Phase, it *Item) error {
	record := func(in Incident) error {
		t := in.CreatedAt
		if t.IsZero() {
			t = e.now()
		}
		return e.update(d, func() {
			it.IncidentID, it.IncidentURL, it.IncidentStatus, it.FiredAt = in.ID, in.HTMLURL, in.Status, &t
		})
	}
	if it.IncidentIntent {
		in, err := findOwnIncident(ctx, c, d, it)
		if err != nil {
			return err
		}
		if in != nil {
			return record(*in)
		}
	} else if err := e.update(d, func() { it.IncidentIntent = true }); err != nil {
		return err
	}
	title := fmt.Sprintf("%s %s", titlePrefix, it.EPName)
	in, err := c.createIncident(ctx, d.Config.FromEmail, it.ServiceID, incidentKey(d.ID, it.EPID), title, incidentBody(d, it))
	if err != nil {
		found, ferr := findOwnIncident(ctx, c, d, it)
		if ferr != nil || found == nil {
			return e.failCreate(d, p, it, "create incident", err)
		}
		in = *found
	}
	if err := record(in); err != nil {
		return err
	}
	e.audit(d, p.Number, actorApp, "create incident", it.EPName, nil, in.ID)
	return nil
}

func (e *Engine) create(c *Client, d *Drill, p *Phase) error {
	ctx := context.Background()
	interrupted := func() bool { return e.stopping() || e.ending(d) != "" }

	for _, it := range p.Items {
		if interrupted() {
			break
		}
		if it.ServiceID == "" && it.CreateError == "" {
			if err := e.createService(ctx, c, d, p, it); err != nil {
				return err
			}
		}
	}
	if !interrupted() {
		var wg sync.WaitGroup
		errs := make(chan error, len(p.Items))
		for _, it := range p.Items {
			if it.ServiceID == "" || it.IncidentID != "" || it.CreateError != "" {
				continue
			}
			wg.Add(1)
			go func(it *Item) {
				defer wg.Done()
				if err := e.createIncident(ctx, c, d, p, it); err != nil {
					errs <- err
				}
			}(it)
		}
		wg.Wait()
		close(errs)
		if err := <-errs; err != nil {
			return err
		}
	}
	if e.stopping() || e.ending(d) == EndCancel {
		return nil
	}
	// the clock starts once the last creation call has returned
	due := e.now().Add(e.wait).Round(0)
	return e.update(d, func() {
		paged := false
		for _, it := range p.Items {
			paged = paged || it.IncidentID != "" || it.IncidentIntent
		}
		p.Status, p.ReviewDueAt, d.Error = PhaseWaiting, &due, ""
		if !paged {
			p.Status = PhaseReviewing // nothing to wait for
		}
		d.Report = buildReport(d, e.now())
	})
}

func serviceIDs(p *Phase) []string {
	var out []string
	for _, it := range p.Items {
		if it.ServiceID != "" {
			out = append(out, it.ServiceID)
		}
	}
	return out
}

func (e *Engine) waitPhase(c *Client, d *Drill, p *Phase) error {
	e.mu.Lock()
	now := e.now()
	due := d.Ending == EndReview || p.ReviewNow || p.ReviewDueAt == nil || !now.Before(*p.ReviewDueAt)
	var left time.Duration
	if !due {
		left = p.ReviewDueAt.Sub(now)
	}
	e.mu.Unlock()
	if due {
		return e.update(d, func() { p.Status = PhaseReviewing })
	}
	if ids := serviceIDs(p); len(ids) > 0 {
		incs, err := c.serviceIncidents(context.Background(), ids)
		e.mu.Lock()
		if err != nil {
			d.Error = "incident status refresh failed: " + err.Error()
		} else {
			d.Error = ""
			status := map[string]string{}
			for _, in := range incs {
				status[in.ID] = in.Status
			}
			for _, it := range p.Items {
				if s := status[it.IncidentID]; s != "" {
					it.IncidentStatus = s
				}
			}
		}
		e.mu.Unlock()
	}
	e.sleep(min(e.poll, left))
	return nil
}

// adoptUnrecorded finds services and incidents whose creation was started but
// never recorded, so that they are reviewed and cleaned up.
func (e *Engine) adoptUnrecorded(ctx context.Context, c *Client, d *Drill, p *Phase) {
	for _, it := range p.Items {
		if it.ServiceIntent && it.ServiceID == "" && !it.ServiceDeleted {
			s, err := findOwnService(ctx, c, d, it)
			if err != nil {
				e.audit(d, p.Number, actorApp, "find service", it.ServiceName, err, "")
				_ = e.update(d, func() { it.CleanupError = "could not check whether the service exists: " + err.Error() })
				continue
			}
			if s != nil {
				_ = e.update(d, func() { it.ServiceID, it.ServiceURL = s.ID, s.HTMLURL })
			}
		}
		if it.IncidentIntent && it.IncidentID == "" && it.ServiceID != "" && !it.ServiceDeleted {
			in, err := findOwnIncident(ctx, c, d, it)
			if err != nil {
				e.audit(d, p.Number, actorApp, "find incident", it.EPName, err, "")
				continue
			}
			if in != nil {
				_ = e.update(d, func() { it.IncidentID, it.IncidentURL, it.IncidentStatus = in.ID, in.HTMLURL, in.Status })
			}
		}
	}
}

// failedNotifyUsers are the IDs of the users that have a failed notification in logs.
func failedNotifyUsers(logs []json.RawMessage) []string {
	seen := map[string]bool{}
	for _, raw := range logs {
		var le logEntry
		if json.Unmarshal(raw, &le) == nil && le.Type == "notify_log_entry" && le.User != nil && notifyFailed(le.Channel.Notification.Status) {
			seen[le.User.ID] = true
		}
	}
	return sortedKeys(seen)
}

// userEmails returns the email of each of ids, adding to have. A user PagerDuty
// does not know is stored with a blank email so that it is not asked for again.
func userEmails(ctx context.Context, c *Client, ids []string, have map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range have {
		out[k] = v
	}
	var firstErr error
	for _, id := range ids {
		if _, ok := out[id]; ok {
			continue
		}
		var res struct {
			User User `json:"user"`
		}
		switch err := c.get(ctx, "/users/"+url.PathEscape(id), nil, &res); {
		case err == nil:
			out[id] = res.User.Email
		case isNotFound(err):
			out[id] = ""
		case firstErr == nil:
			firstErr = err
		}
	}
	if len(out) == 0 {
		out = nil
	}
	return out, firstErr
}

func (e *Engine) gather(ctx context.Context, c *Client, d *Drill, p *Phase, it *Item) error {
	raw, err := c.rawIncident(ctx, it.IncidentID)
	var logs []json.RawMessage
	if err == nil {
		logs, err = c.logEntries(ctx, it.IncidentID)
	}
	e.audit(d, p.Number, actorApp, "gather", it.EPName, err, it.IncidentID)
	if err != nil {
		return e.update(d, func() { it.GatherDone, it.GatherError = true, err.Error() })
	}
	var in Incident
	_ = json.Unmarshal(raw, &in)
	// emails of the users with a failed notification; a failure here only leaves them blank
	emails, eerr := userEmails(ctx, c, failedNotifyUsers(logs), nil)
	if eerr != nil {
		e.audit(d, p.Number, actorApp, "gather user emails", it.EPName, eerr, it.IncidentID)
	}
	return e.update(d, func() {
		it.GatherDone, it.GatherError = true, ""
		it.Gathered = &Gathered{At: e.now(), Incident: raw, LogEntries: logs, Users: emails}
		if in.Status != "" {
			it.IncidentStatus = in.Status
		}
	})
}

// resolve resolves the item's incident if it is still open.
func (e *Engine) resolve(ctx context.Context, c *Client, d *Drill, p *Phase, it *Item) error {
	var in Incident
	raw, gerr := c.rawIncident(ctx, it.IncidentID)
	if gerr == nil {
		_ = json.Unmarshal(raw, &in)
	}
	if in.Status == "resolved" {
		return e.update(d, func() {
			it.ResolveDone, it.ResolveError, it.IncidentStatus = true, "", "resolved"
			it.ResolvedByApp = it.ResolveIntent
		})
	}
	if err := e.update(d, func() { it.ResolveIntent = true }); err != nil {
		return err
	}
	err := c.resolveIncident(ctx, d.Config.FromEmail, it.IncidentID)
	e.audit(d, p.Number, actorApp, "resolve incident", it.EPName, err, it.IncidentID)
	return e.update(d, func() {
		it.ResolveDone = true
		if err != nil {
			it.ResolveError = err.Error()
			return
		}
		it.ResolveError, it.ResolvedByApp, it.IncidentStatus = "", true, "resolved"
	})
}

// remove deletes a service this drill created, by its saved ID.
func (e *Engine) remove(ctx context.Context, c *Client, d *Drill, p *Phase, it *Item) error {
	err := c.deleteService(ctx, it.ServiceID)
	for i := 1; i < 3 && err != nil && !e.stopping(); i++ {
		e.sleep(time.Duration(i) * e.retry / 15)
		err = c.deleteService(ctx, it.ServiceID)
	}
	e.audit(d, p.Number, actorApp, "delete service", it.ServiceName, err, it.ServiceID)
	return e.update(d, func() {
		if err != nil {
			it.CleanupError = err.Error()
			return
		}
		it.ServiceDeleted, it.CleanupError = true, ""
	})
}

// review runs the steps in order; each is skipped once it has completed.
func (e *Engine) review(c *Client, d *Drill, p *Phase) error {
	ctx := context.Background()
	// 1. gather
	if !p.Gathered {
		e.adoptUnrecorded(ctx, c, d, p)
		for _, it := range p.Items {
			if e.stopping() {
				return nil
			}
			if it.IncidentID != "" && !it.GatherDone {
				if err := e.gather(ctx, c, d, p, it); err != nil {
					return err
				}
			}
		}
		if err := e.update(d, func() { p.Gathered = true }); err != nil {
			return err
		}
	}
	if e.stopping() {
		return nil
	}
	// 2. report, saved before anything is resolved or removed
	if !p.Reported {
		err := e.update(d, func() { p.Reported = true; d.Report = buildReport(d, e.now()) })
		e.audit(d, p.Number, actorApp, "review report", "", err, "")
		if err != nil {
			e.mu.Lock()
			p.Reported = false
			e.mu.Unlock()
			return err
		}
	}
	// 3. resolve
	if !p.Resolved {
		for _, it := range p.Items {
			if e.stopping() {
				return nil
			}
			if it.IncidentID != "" && !it.ResolveDone {
				if err := e.resolve(ctx, c, d, p, it); err != nil {
					return err
				}
			}
		}
		if err := e.update(d, func() { p.Resolved = true }); err != nil {
			return err
		}
	}
	// 4. cleanup
	if !p.Cleaned {
		e.adoptUnrecorded(ctx, c, d, p)
		for _, it := range p.Items {
			if e.stopping() {
				return nil
			}
			if it.ServiceID != "" && !it.ServiceDeleted {
				if err := e.remove(ctx, c, d, p, it); err != nil {
					return err
				}
			}
		}
		if err := e.update(d, func() { p.Cleaned = true }); err != nil {
			return err
		}
	}
	// 5. outcomes
	now := e.now()
	err := e.update(d, func() {
		p.Status, p.EndedAt, d.Error = PhaseDone, &now, ""
		d.Report = buildReport(d, now)
	})
	if err == nil {
		e.audit(d, p.Number, actorApp, "phase complete", "", nil, "")
	}
	return err
}

// tidy resolves open incidents and removes remaining services of a phase.
func (e *Engine) tidy(c *Client, d *Drill, p *Phase) error {
	ctx := context.Background()
	e.adoptUnrecorded(ctx, c, d, p)
	for _, it := range p.Items {
		if e.stopping() {
			return nil
		}
		if it.ServiceDeleted {
			continue
		}
		if it.IncidentID != "" && (!it.ResolveDone || it.ResolveError != "") {
			if err := e.resolve(ctx, c, d, p, it); err != nil {
				return err
			}
		}
		if it.ServiceID != "" {
			if err := e.remove(ctx, c, d, p, it); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) cancelPhase(c *Client, d *Drill, p *Phase) error {
	if err := e.tidy(c, d, p); err != nil || e.stopping() {
		return err
	}
	now := e.now()
	err := e.update(d, func() {
		p.Status, p.EndedAt = PhaseCancelled, &now
		d.Report = buildReport(d, now)
	})
	e.audit(d, p.Number, actorApp, "phase cancelled", "", err, "")
	return err
}

// finishEnd retries any leftover cleanup and closes the drill.
func (e *Engine) finishEnd(c *Client, d *Drill) error {
	for _, p := range d.Phases {
		if p.Status == PhaseDone || p.Status == PhaseCancelled {
			if err := e.tidy(c, d, p); err != nil || e.stopping() {
				return err
			}
		}
	}
	leftover := 0
	err := e.update(d, func() {
		for _, p := range d.Phases {
			if p.Status == PhasePending {
				p.Status = PhaseCancelled
			}
			for _, it := range p.Items {
				if it.ServiceIntent && !it.ServiceDeleted && (it.ServiceID != "" || it.CleanupError != "") {
					leftover++
				}
			}
		}
		note := "ended"
		if leftover > 0 {
			note = fmt.Sprintf("ended with %d service(s) that could not be removed: see the report", leftover)
		}
		e.markEnded(d, note)
		d.Error = ""
		d.Report = buildReport(d, e.now())
	})
	var cause error
	if leftover > 0 {
		cause = errors.New(d.EndNote)
	}
	e.audit(d, 0, actorApp, "drill end", "", cause, "")
	return err
}
