package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

type Window struct {
	Name  string `json:"name"`
	Start string `json:"start"` // MM-DD-YYYY
	End   string `json:"end"`   // MM-DD-YYYY, inclusive
}

type Settings struct {
	APIKey           string   `json:"api_key"`
	ExcludedUsers    []string `json:"excluded_users"`
	IncludedTeams    []string `json:"included_teams"` // when non-empty, only these teams are in scope
	ExcludedTeams    []string `json:"excluded_teams"`
	ExcludedServices []string `json:"excluded_services"`
	ExcludedRoles    []string `json:"excluded_roles"`
	// EmailOnlyTeams: teams whose members can only be notified by email. Their
	// members count as ready for notifications and are never listed as not ready.
	EmailOnlyTeams []string `json:"email_only_teams"`
	// IncludedEPs: escalation policies without an in-scope service that are
	// counted in the readiness metrics anyway (chosen on the review page)
	IncludedEPs    []string `json:"included_eps"`
	TargetDate     string   `json:"target_date"`  // MM-DD-YYYY, through the end of this day
	SeasonStart    string   `json:"season_start"` // MM-DD-YYYY
	HolidayWindows []Window `json:"holiday_windows"`
	TimeZone       string   `json:"time_zone"`
	RedBelow       float64  `json:"red_below"`
	AmberBelow     float64  `json:"amber_below"`
	// ShowBurndown shows the burndown charts on the page and in the Excel
	// report. History is saved either way.
	ShowBurndown bool `json:"show_burndown"`
}

func defaultSettings() Settings {
	now := time.Now()
	y := now.Year() // season start year: the season runs 11/23 through 1/15
	if now.Month() == time.January && now.Day() <= 16 {
		y--
	}
	d := func(m time.Month, day, yr int) string {
		return time.Date(yr, m, day, 0, 0, 0, 0, time.UTC).Format("01-02-2006")
	}
	return Settings{
		ExcludedRoles: []string{"read_only_user", "read_only_limited_user", "restricted_access"},
		TargetDate:    d(time.January, 15, y+1),
		SeasonStart:   d(time.November, 23, y),
		HolidayWindows: []Window{
			{"Thanksgiving", d(time.November, 26, y), d(time.November, 29, y)},
			{"Christmas", d(time.December, 24, y), d(time.December, 27, y)},
			{"New Years", d(time.December, 31, y), d(time.January, 3, y+1)},
		},
		TimeZone:   "America/New_York",
		RedBelow:   60,
		AmberBelow: 95,
	}
}

type Store struct {
	mu   sync.Mutex
	path string
	s    Settings
}

func loadDotEnv(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

func NewStore(path string) *Store {
	st := &Store{path: path, s: defaultSettings()}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st.s)
		// A saved file from before dates carried a year: fall back to defaults.
		def := defaultSettings()
		if _, err := time.Parse("01-02-2006", st.s.TargetDate); err != nil {
			st.s.TargetDate = def.TargetDate
		}
		if _, err := time.Parse("01-02-2006", st.s.SeasonStart); err != nil {
			st.s.SeasonStart = def.SeasonStart
		}
		for _, w := range st.s.HolidayWindows {
			_, e1 := time.Parse("01-02-2006", w.Start)
			_, e2 := time.Parse("01-02-2006", w.End)
			if e1 != nil || e2 != nil {
				st.s.HolidayWindows = def.HolidayWindows
				break
			}
		}
	}
	return st
}

func (st *Store) Get() Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.s
}

func (st *Store) Set(n Settings) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if strings.TrimSpace(n.APIKey) == "" {
		n.APIKey = st.s.APIKey // blank means "keep existing"
	}
	st.s = n
	b, _ := json.MarshalIndent(n, "", "  ")
	return os.WriteFile(st.path, b, 0o600)
}

func cleanList(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func toSet(in []string) map[string]bool {
	m := map[string]bool{}
	for _, v := range in {
		m[v] = true
	}
	return m
}
