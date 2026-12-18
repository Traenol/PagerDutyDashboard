package main

// The real services behind each escalation policy, and the per-user view of a
// drill's incidents.

import (
	"context"
	"sort"
	"strings"
)

// epServices returns, per escalation policy, the services that use it. The
// temporary services a drill creates are not real services and are left out.
func epServices(ctx context.Context, c *Client) (map[string][]Ref, error) {
	all, err := fetchAll[DrillService](ctx, c, "/services", nil, "services")
	if err != nil {
		return nil, err
	}
	out := map[string][]Ref{}
	for _, s := range all {
		if strings.Contains(s.Description, "pd-drill:") {
			continue
		}
		out[s.EscalationPolicy.ID] = append(out[s.EscalationPolicy.ID], Ref{ID: s.ID, Summary: s.Name})
	}
	for _, l := range out {
		sort.Slice(l, func(i, j int) bool { return l[i].ID < l[j].ID })
	}
	return out, nil
}

// serviceList is a policy's services as recorded: empty, not nil, when it has
// none, because nil means the plan predates the list.
func serviceList(m map[string][]Ref, epID string) []Ref {
	return append([]Ref{}, m[epID]...)
}

// teamServiceIDs is the services of a team's policies in the drill, each once.
func teamServiceIDs(d *Drill, team string) string {
	seen := map[string]bool{}
	var ids []string
	recorded := true
	for _, ep := range d.Plan.EPs {
		if ep.TeamName != team {
			continue
		}
		recorded = recorded && ep.Services != nil
		for _, s := range ep.Services {
			if !seen[s.ID] {
				seen[s.ID] = true
				ids = append(ids, s.ID)
			}
		}
	}
	if !recorded && len(ids) == 0 {
		return "(not recorded: press Rebuild report)"
	}
	sort.Strings(ids)
	return strings.Join(ids, "; ")
}

func teamID(d *Drill, team string) string {
	for i, name := range d.Config.TeamNames {
		if name == team && i < len(d.Config.TeamIDs) {
			return d.Config.TeamIDs[i]
		}
	}
	return ""
}

// incidentUser is what one user did on one incident.
type incidentUser struct {
	name     string
	notified bool
	seconds  *float64 // from the incident's creation to this user's acknowledgement
}

// usersSheet has one row per user of the drill's policies. The columns that
// list values give one per incident, in the order of the Incidents column.
// MTTA is the user's own mean over the incidents they acknowledged.
func usersSheet(d *Drill, incidents []IncidentRow) sheet {
	s := sheet{name: "Users", cols: []string{"Name", "Email", "Teams", "Escalation policies", "Incidents notified on", "Incidents acknowledged by user",
		"Incidents", "Incident acknowledged (by anyone)", "Acknowledged by this user", "MTTA (minutes)"}}
	type row struct {
		id, name, email        string
		teams, eps             map[string]bool
		notified, acked        int
		seconds                float64 // summed over the acknowledged incidents
		incidents, anyone, own []string
	}
	rows := map[string]*row{}
	get := func(id string) *row {
		if rows[id] == nil {
			rows[id] = &row{id: id, teams: map[string]bool{}, eps: map[string]bool{}}
		}
		return rows[id]
	}
	for _, ep := range d.Plan.EPs {
		for _, m := range ep.Members {
			r := get(m.ID)
			r.name, r.email = m.Name, m.Email
			r.teams[ep.TeamName], r.eps[ep.Name] = true, true
		}
	}
	emails := map[string]string{}
	for _, p := range d.Phases {
		for _, it := range p.Items {
			if it.Gathered != nil {
				for id, e := range it.Gathered.Users {
					emails[id] = e
				}
			}
		}
	}
	yes := map[bool]string{true: "Yes", false: "No"}
	for _, in := range incidents {
		ids := sortedKeys(in.people)
		for _, id := range ids {
			u := in.people[id]
			r := get(id)
			if r.name == "" {
				r.name, r.email = u.name, emails[id]
			}
			r.teams[in.Team], r.eps[in.EP] = true, true
			if u.notified {
				r.notified++
			}
			if u.seconds != nil {
				r.acked++
				r.seconds += *u.seconds
			}
			r.incidents = append(r.incidents, in.IncidentID)
			r.anyone = append(r.anyone, yes[in.MTTASeconds != nil])
			r.own = append(r.own, yes[u.seconds != nil])
		}
	}
	list := make([]*row, 0, len(rows))
	for _, r := range rows {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].name+list[i].id < list[j].name+list[j].id })
	for _, r := range list {
		join := func(l []string) string { return strings.Join(l, "; ") }
		var mtta *float64 // nil: they acknowledged nothing
		if r.acked > 0 {
			v := r.seconds / float64(r.acked)
			mtta = &v
		}
		s.rows = append(s.rows, []any{r.name, r.email, join(sortedKeys(r.teams)), join(sortedKeys(r.eps)), r.notified, r.acked,
			join(r.incidents), join(r.anyone), join(r.own), minutes(mtta)})
	}
	return s
}
