package main

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const managerListFile = "manager_list.csv"

// loadManagerList reads the ServiceNow export of assignment group managers.
// It returns team ID -> manager emails. found is false when no file exists
// (callers then fall back to the PagerDuty team role of manager).
// Columns used: x_pd_integration_pagerduty_team, manager.email and,
// optionally, manager.x_pd_integration_pagerduty_id (to honour excluded users).
func loadManagerList(excludedUsers map[string]bool) (m map[string][]string, found bool, path string, err error) {
	var candidates []string
	if exe, e := os.Executable(); e == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), managerListFile))
	}
	candidates = append(candidates, managerListFile) // working directory
	for _, c := range candidates {
		if st, e := os.Stat(c); e == nil && !st.IsDir() {
			path = c
			break
		}
	}
	if path == "" {
		return nil, false, "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, true, path, err
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	hdr, err := r.Read()
	if err != nil {
		return nil, true, path, fmt.Errorf("%s: cannot read header: %w", managerListFile, err)
	}
	col := map[string]int{}
	for i, h := range hdr {
		h = strings.TrimPrefix(h, "\ufeff") // Excel BOM
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	ti, ok1 := col["x_pd_integration_pagerduty_team"]
	ei, ok2 := col["manager.email"]
	if !ok1 || !ok2 {
		return nil, true, path, fmt.Errorf("%s needs the columns x_pd_integration_pagerduty_team and manager.email", managerListFile)
	}
	pi, hasPID := col["manager.x_pd_integration_pagerduty_id"]

	get := func(rec []string, i int) string {
		if i < len(rec) {
			return strings.TrimSpace(rec[i])
		}
		return ""
	}
	m = map[string][]string{}
	seen := map[string]bool{}
	for {
		rec, e := r.Read()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return nil, true, path, e
		}
		email := get(rec, ei)
		if email == "" || (hasPID && excludedUsers[get(rec, pi)]) {
			continue
		}
		for _, team := range strings.FieldsFunc(get(rec, ti), func(c rune) bool { return c == ',' || c == ';' || c == ' ' }) {
			k := team + "|" + strings.ToLower(email)
			if !seen[k] {
				seen[k] = true
				m[team] = append(m[team], email)
			}
		}
	}
	return m, true, path, nil
}
