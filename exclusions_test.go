package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestExclusionsSheet(t *testing.T) {
	s := Settings{
		IncludedTeams:    []string{"TINC"}, // scope, not an exclusion
		ExcludedUsers:    []string{"UGONE", "U1"},
		ExcludedTeams:    []string{"T1"},
		ExcludedServices: []string{"S1"},
		EmailOnlyTeams:   []string{"T2"},
		ExcludedRoles:    []string{"read_only_user"},
	}
	users := []User{{ID: "U1", Name: "Ann", Email: "ann@example.com"}, {ID: "U2", Role: "read_only_user"}, {ID: "U3", Role: "read_only_user"}}
	teams := []Team{{ID: "T1", Name: "Old team"}, {ID: "T2", Name: "Email team"}, {ID: "TINC", Name: "Included"}}
	ex := buildExclusions(s, users, teams, []Service{{ID: "S1", Name: "Legacy"}})
	var got []string
	for _, e := range ex {
		got = append(got, e.Type+":"+e.Name+":"+e.Email+":"+e.Details)
	}
	want := "User:(not found in PagerDuty)::|User:Ann:ann@example.com:|Team:Old team::|Service:Legacy::|Email-only team:Email team::|Base role:read_only_user::2 users have this role"
	if strings.Join(got, "|") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(got, "|"), want)
	}

	rep := &Report{Exclusions: ex}
	data, err := BuildWorkbook(rep, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.Join(f.GetSheetList(), "|"), "|Exclusions") {
		t.Fatal(f.GetSheetList())
	}
	if v, _ := f.GetCellValue("Exclusions", "C3"); v != "Ann" {
		t.Fatal("C3:", v)
	}
	if data, err = BuildWorkbook(&Report{}, nil); err != nil {
		t.Fatal(err)
	}
	f, _ = excelize.OpenReader(bytes.NewReader(data))
	if v, _ := f.GetCellValue("Exclusions", "A2"); !strings.HasPrefix(v, "No exclusions") {
		t.Fatal("empty:", v)
	}
}
