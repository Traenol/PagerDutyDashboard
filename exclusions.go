package main

import (
	"fmt"
	"sort"

	"github.com/xuri/excelize/v2"
)

// Exclusion is one row of the export's Exclusions sheet: a setting that takes
// something out of the readiness metrics, as it stood when the report ran.
type Exclusion struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Email   string `json:"email,omitempty"`
	Effect  string `json:"effect"`
	Details string `json:"details,omitempty"`
}

const notInPD = "(not found in PagerDuty)"

// buildExclusions lists the exclusion settings with names looked up in the
// data the run loaded. The team include list is scope, not an exclusion, so it
// is left out.
func buildExclusions(s Settings, users []User, teams []Team, svcs []Service) []Exclusion {
	userByID := map[string]User{}
	byRole := map[string]int{}
	for _, u := range users {
		userByID[u.ID] = u
		byRole[u.Role]++
	}
	teamName := map[string]string{}
	for _, t := range teams {
		teamName[t.ID] = t.Name
	}
	svcName := map[string]string{}
	for _, sv := range svcs {
		svcName[sv.ID] = sv.Name
	}
	or := func(name string) string {
		if name == "" {
			return notInPD
		}
		return name
	}
	out := []Exclusion{}
	add := func(group []Exclusion) {
		sort.SliceStable(group, func(i, j int) bool { return group[i].Name < group[j].Name })
		out = append(out, group...)
	}
	var g []Exclusion
	for _, id := range s.ExcludedUsers {
		u := userByID[id]
		g = append(g, Exclusion{Type: "User", ID: id, Name: or(u.Name), Email: u.Email, Effect: "Left out of all metrics"})
	}
	add(g)
	g = nil
	for _, id := range s.ExcludedTeams {
		g = append(g, Exclusion{Type: "Team", ID: id, Name: or(teamName[id]), Effect: "Left out of all metrics, with services that belong only to excluded teams"})
	}
	add(g)
	g = nil
	for _, id := range s.ExcludedServices {
		g = append(g, Exclusion{Type: "Service", ID: id, Name: or(svcName[id]), Effect: "Left out of all metrics"})
	}
	add(g)
	g = nil
	for _, id := range s.EmailOnlyTeams {
		g = append(g, Exclusion{Type: "Email-only team", ID: id, Name: or(teamName[id]), Effect: "No SMS/phone/push rule needed for this team in Notification Readiness and Team Readiness; members on other teams are still checked for those"})
	}
	add(g)
	g = nil
	for _, r := range s.ExcludedRoles {
		g = append(g, Exclusion{Type: "Base role", Name: r, Effect: "Users with this role are left out of all metrics", Details: fmt.Sprintf("%d users have this role", byRole[r])})
	}
	add(g)
	return out
}

// addExclusions adds the Exclusions sheet: only the exclusion settings.
func addExclusions(f *excelize.File, ex []Exclusion, head, wrap int) {
	const sh = "Exclusions"
	_, _ = f.NewSheet(sh)
	cols := []string{"Type", "PagerDuty ID", "Name", "Email", "Effect", "Details"}
	widths := []float64{18, 16, 34, 32, 60, 26}
	for i, c := range cols {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		_ = f.SetCellValue(sh, cell, c)
		n, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(sh, n, n, widths[i])
	}
	_ = f.SetCellStyle(sh, "A1", "F1", head)
	if len(ex) == 0 {
		_ = f.SetCellValue(sh, "A2", "No exclusions were set for this run.")
		return
	}
	for r, e := range ex {
		for i, v := range []string{e.Type, e.ID, e.Name, e.Email, e.Effect, e.Details} {
			cell, _ := excelize.CoordinatesToCellName(i+1, r+2)
			_ = f.SetCellValue(sh, cell, v)
		}
	}
	last, _ := excelize.CoordinatesToCellName(len(cols), len(ex)+1)
	_ = f.SetCellStyle(sh, "A2", last, wrap)
	_ = f.AutoFilter(sh, "A1:"+last, nil)
	_ = f.SetPanes(sh, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
}
