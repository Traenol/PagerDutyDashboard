package main

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// EPMember is somebody an escalation policy can page at any time, whether or
// not they are on call during a drill phase.
type EPMember struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// scheduleUsers returns everyone on a schedule. v3 (shift-based) schedules
// list members under each rotation event; ended events are skipped.
func scheduleUsers(ctx context.Context, c *Client, t Ref, now time.Time) ([]string, error) {
	var out []string
	if t.Type != "schedule_v3_reference" {
		var r struct {
			Schedule struct {
				Users []Ref `json:"users"`
			} `json:"schedule"`
		}
		if err := c.get(ctx, "/schedules/"+url.PathEscape(t.ID), nil, &r); err != nil {
			return nil, err
		}
		for _, u := range r.Schedule.Users {
			out = append(out, u.ID)
		}
		return out, nil
	}
	var r struct {
		Schedule struct {
			Rotations []struct {
				Events []struct {
					EffectiveUntil *time.Time `json:"effective_until"`
					Assignment     struct {
						Members []struct {
							UserID string `json:"user_id"`
						} `json:"members"`
					} `json:"assignment_strategy"`
				} `json:"events"`
			} `json:"rotations"`
		} `json:"schedule"`
	}
	if err := c.get(ctx, "/v3/schedules/"+url.PathEscape(t.ID), nil, &r); err != nil {
		return nil, err
	}
	for _, rot := range r.Schedule.Rotations {
		for _, ev := range rot.Events {
			if ev.EffectiveUntil != nil && ev.EffectiveUntil.Before(now) {
				continue
			}
			for _, m := range ev.Assignment.Members {
				if m.UserID != "" { // a gap in the rotation has no user
					out = append(out, m.UserID)
				}
			}
		}
	}
	return out, nil
}

// epMembers returns, per escalation policy, every user it targets: directly,
// through a schedule or through a team, on any level. Sorted by name.
func epMembers(ctx context.Context, c *Client, eps []EscalationPolicy, now time.Time) (map[string][]EPMember, error) {
	users, err := fetchAll[User](ctx, c, "/users", nil, "users")
	if err != nil {
		return nil, err
	}
	byID := map[string]User{}
	for _, u := range users {
		byID[u.ID] = u
	}

	// each schedule and team once, however many policies use it
	targets := map[string]Ref{}
	for _, ep := range eps {
		for _, r := range ep.Rules {
			for _, t := range r.Targets {
				if strings.HasPrefix(t.Type, "schedule") || strings.HasPrefix(t.Type, "team") {
					targets[t.ID] = t
				}
			}
		}
	}
	behind := map[string][]string{} // schedule or team -> user IDs
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
	)
	for _, t := range targets {
		wg.Add(1)
		go func(t Ref) { // held back by the shared rate limiter
			defer wg.Done()
			var ids []string
			var err error
			if strings.HasPrefix(t.Type, "team") {
				var ms []Member
				ms, err = fetchAll[Member](ctx, c, "/teams/"+url.PathEscape(t.ID)+"/members", nil, "members")
				for _, m := range ms {
					ids = append(ids, m.User.ID)
				}
			} else {
				ids, err = scheduleUsers(ctx, c, t, now)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			behind[t.ID] = ids
		}(t)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	out := map[string][]EPMember{}
	for _, ep := range eps {
		seen := map[string]bool{}
		list := []EPMember{} // empty, not nil: nil means the plan predates this list
		add := func(id string) {
			if seen[id] {
				return
			}
			seen[id] = true
			u, ok := byID[id]
			if !ok {
				u.Name = "(not found in PagerDuty: " + id + ")"
			}
			list = append(list, EPMember{id, u.Name, u.Email})
		}
		for _, r := range ep.Rules {
			for _, t := range r.Targets {
				if strings.HasPrefix(t.Type, "user") {
					add(t.ID)
					continue
				}
				for _, id := range behind[t.ID] {
					add(id)
				}
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name+list[i].ID < list[j].Name+list[j].ID })
		out[ep.ID] = list
	}
	return out, nil
}

// epUsersSheet lists everyone on each policy of the drill.
func epUsersSheet(d *Drill) sheet {
	s := sheet{name: "EP users", cols: []string{"Escalation policy", "Team", "Name", "Email"}}
	eps := append([]*PlanEP(nil), d.Plan.EPs...)
	sort.SliceStable(eps, func(i, j int) bool { return eps[i].Name < eps[j].Name })
	for _, e := range eps {
		switch {
		case e.Members == nil:
			s.rows = append(s.rows, []any{e.Name, e.TeamName, "(not recorded: this drill was planned before this sheet was added)", ""})
		case len(e.Members) == 0:
			s.rows = append(s.rows, []any{e.Name, e.TeamName, "(no users on this policy)", ""})
		}
		for _, m := range e.Members {
			s.rows = append(s.rows, []any{e.Name, e.TeamName, m.Name, m.Email})
		}
	}
	return s
}
