package main

// Checks that the PagerDuty IDs held in ServiceNow records point at the right
// PagerDuty objects: users, assignment groups (teams) and CIs (services).

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// pdTarget is a PagerDuty object a ServiceNow record may point at.
type pdTarget struct {
	Name  string // what the match field is compared with
	Label string
	URL   string
}

type snowMapping struct {
	key    string // check ID prefix
	label  string // "ServiceNow users"
	pdKind string // "PagerDuty users"
	table  SNowTable
	byID   map[string]pdTarget
	// match names the PagerDuty value the match field is compared with
	match string
	// sharedOK: several records may hold the same PagerDuty ID (assignment
	// groups), so sharing is not reported
	sharedOK bool
}

// snowMappings lists the mappings that are switched on, with the PagerDuty side.
func snowMappings(sn SNowConfig, snap *pdSnapshot) []snowMapping {
	users := map[string]pdTarget{}
	for _, u := range snap.Users {
		users[u.ID] = pdTarget{Name: u.Email, Label: u.Name, URL: u.HTMLURL}
	}
	teams := map[string]pdTarget{}
	for _, t := range snap.Teams {
		teams[t.ID] = pdTarget{Name: t.Name, Label: t.Name, URL: t.HTMLURL}
	}
	svcs := map[string]pdTarget{}
	for _, s := range snap.Services {
		svcs[s.ID] = pdTarget{Name: s.Name, Label: s.Name, URL: s.HTMLURL}
	}
	var out []snowMapping
	for _, m := range []snowMapping{
		{key: "snow.users", label: "ServiceNow users", pdKind: "PagerDuty users", table: sn.Users, byID: users, match: "email"},
		{key: "snow.groups", label: "ServiceNow assignment groups", pdKind: "PagerDuty teams", table: sn.Groups, byID: teams, match: "name", sharedOK: true},
		{key: "snow.cis", label: "ServiceNow CIs", pdKind: "PagerDuty services", table: sn.CIs, byID: svcs, match: "name"},
	} {
		if m.table.Table != "" {
			out = append(out, m)
		}
	}
	return out
}

// rowName is what a ServiceNow record is called in the lists.
func rowName(r map[string]string, t SNowTable) string {
	for _, f := range []string{"name", t.MatchField, "sys_id"} {
		if f != "" && r[f] != "" {
			return r[f]
		}
	}
	return "(unnamed)"
}

// evalMapping runs the checks of one mapping on the ServiceNow rows. A record
// with no PagerDuty ID is skipped: not every record is onboarded.
func evalMapping(st Settings, sn SNowConfig, m snowMapping, rows []map[string]string) []Check {
	t := m.table
	link := func(r map[string]string) string {
		if sn.URL == "" {
			return ""
		}
		return fmt.Sprintf("%s/nav_to.do?uri=%s.do?sys_id=%s", sn.URL, t.Table, r["sys_id"])
	}
	var dangling, shared, differs []HealthItem
	withID := 0
	count := map[string]int{}
	for _, r := range rows {
		if id := strings.TrimSpace(r[t.IDField]); id != "" {
			count[id]++
		}
	}
	referenced := map[string]bool{}
	for _, r := range rows {
		id := strings.TrimSpace(r[t.IDField])
		name := rowName(r, t)
		if id == "" {
			continue
		}
		withID++
		referenced[id] = true
		if count[id] > 1 && !m.sharedOK {
			shared = append(shared, HealthItem{name, fmt.Sprintf("%s is also on %d other record(s)", id, count[id]-1), link(r)})
		}
		pd, ok := m.byID[id]
		if !ok {
			dangling = append(dangling, HealthItem{name, id + " does not exist in PagerDuty", link(r)})
			continue
		}
		if t.MatchField != "" && lcase(r[t.MatchField]) != lcase(pd.Name) {
			differs = append(differs, HealthItem{name, fmt.Sprintf("%s is %q in ServiceNow and %q in PagerDuty (%s)", m.match, r[t.MatchField], pd.Name, id), pd.URL})
		}
	}
	var unmapped []HealthItem
	ids := make([]string, 0, len(m.byID))
	for id := range m.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !referenced[id] {
			p := m.byID[id]
			unmapped = append(unmapped, HealthItem{p.Label, "no " + m.label + " record holds " + id, p.URL})
		}
	}
	sortItems := func(l []HealthItem) []HealthItem {
		sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name })
		return l
	}
	k, f := m.key, t.IDField
	checks := []Check{
		newCheck(st, k+".dangling", secSNow, m.label+" whose PagerDuty ID exists",
			"Records with a "+f+" value that matches an existing "+m.pdKind+" ID.", withID, sortItems(dangling)),
		newCheck(st, k+".match", secSNow, m.label+" that agree with PagerDuty",
			"Records whose "+t.MatchField+" equals the "+m.match+" of the "+m.pdKind+" they point at (ignoring case).", withID-len(dangling), sortItems(differs)),
		newCheck(st, k+".reverse", secSNow, m.pdKind+" with a ServiceNow record",
			"All "+m.pdKind+", counted as mapped when a "+m.label+" record holds their ID.", len(m.byID), unmapped),
	}
	if !m.sharedOK {
		checks = append(checks, newCheck(st, k+".shared", secSNow, m.label+" with their own PagerDuty ID",
			"Records whose PagerDuty ID is not also held by another record.", withID, sortItems(shared)))
	}
	return checks
}

// snowChecks reads ServiceNow and checks every mapping that is switched on.
func snowChecks(ctx context.Context, st Settings, sn SNowConfig, snap *pdSnapshot, logf func(string)) []Check {
	maps := snowMappings(sn, snap)
	if !sn.configured() || len(maps) == 0 {
		return []Check{naCheck("snow.setup", secSNow, "ServiceNow mapping", "Compares the PagerDuty IDs held in ServiceNow with PagerDuty.",
			"ServiceNow is not set up: enter the address, user and password, and the tables to check, under Settings.")}
	}
	cl, err := NewSNowClient(sn)
	if err != nil {
		return []Check{naCheck("snow.setup", secSNow, "ServiceNow mapping", "Compares the PagerDuty IDs held in ServiceNow with PagerDuty.", err.Error())}
	}
	var out []Check
	for _, m := range maps {
		logf("Reading " + m.label + " from ServiceNow…")
		rows, err := cl.Rows(ctx, m.table)
		if err != nil {
			out = append(out, naCheck(m.key, secSNow, m.label, "Compares the PagerDuty IDs held in "+m.table.Table+" with PagerDuty.", "could not be read: "+err.Error()))
			continue
		}
		out = append(out, evalMapping(st, sn, m, rows)...)
	}
	return out
}
