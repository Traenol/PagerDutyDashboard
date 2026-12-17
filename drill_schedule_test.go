package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func day(d, h, m int) time.Time { return time.Date(2027, 1, d, h, m, 0, 0, time.UTC) }

func TestScheduleSlots(t *testing.T) {
	// 01-04-2027 is a Monday
	sc := &Schedule{Mode: ScheduleWeekly, StartDate: "01-04-2027", EndDate: "01-10-2027", TimeZone: "UTC", Days: []int{1, 3}, Ranges: []string{"09:00-13:00", "22:00-00:00"}}
	got, err := sc.slots(day(1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, x := range got {
		s = append(s, x.start.Format("02 15:04")+"-"+x.latest.Format("15:04"))
	}
	want := "04 09:00-09:30,04 11:00-11:30,04 22:00-22:30,06 09:00-09:30,06 11:00-11:30,06 22:00-22:30"
	if strings.Join(s, ",") != want {
		t.Fatal(s)
	}
	// past slots are not offered; one that can still be started is
	if got, _ = sc.slots(day(4, 11, 20)); got[0].start != day(4, 11, 0) {
		t.Fatal(got[0])
	}
	all := &Schedule{Mode: ScheduleAllDay, StartDate: "01-04-2027", EndDate: "01-05-2027", TimeZone: "UTC"}
	if got, _ = all.slots(day(1, 0, 0)); len(got) != 24 {
		t.Fatal(len(got))
	}
	for _, bad := range []*Schedule{
		{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-05-2027", TimeZone: "UTC", Windows: []string{"01-04-2027 09:00-10:00"}}, // too short
		{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-05-2027", TimeZone: "UTC", Windows: []string{"01-09-2027 09:00-12:00"}}, // outside
		{Mode: ScheduleWeekly, StartDate: "01-04-2027", EndDate: "01-05-2027", TimeZone: "UTC"},                                             // no days
		{Mode: ScheduleAllDay, StartDate: "01-05-2027", EndDate: "01-04-2027", TimeZone: "UTC"},
		{Mode: ScheduleAllDay, StartDate: "01-04-2027", EndDate: "12-04-2027", TimeZone: "UTC"}, // too long
	} {
		if _, err := bad.slots(day(1, 0, 0)); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// Two policies share a rotation that changes daily: they must go in different
// days to reach both primaries, and must never share a phase's responder.
func TestSchedulePrefersNewResponders(t *testing.T) {
	slots := []slot{{day(4, 9, 0), day(4, 9, 30)}, {day(4, 11, 0), day(4, 11, 30)}, {day(5, 9, 0), day(5, 9, 30)}}
	ann, bob, cat := UserRef{"1", "Ann"}, UserRef{"2", "Bob"}, UserRef{"3", "Cat"}
	rotation := []onCallSpan{{ann, 1, day(4, 0, 0), day(5, 0, 0)}, {bob, 1, day(5, 0, 0), day(6, 0, 0)}}
	spans := map[string][]onCallSpan{"A": rotation, "B": rotation, "C": {{user: cat, level: 1}}}
	eps := []*PlanEP{{EPID: "A", Name: "A"}, {EPID: "B", Name: "B"}, {EPID: "C", Name: "C"}, {EPID: "D", Name: "D"}}
	for seed := uint64(0); seed < 10; seed++ {
		plan := &Plan{Seed: seed}
		phases, err := schedulePhases(plan, eps, nil, slots, spans, 1, 20, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(phases) != 2 || eps[0].Primary[0] == eps[1].Primary[0] || eps[3].FailReason != reasonNoOncalls {
			t.Fatalf("seed %d: %d phases, A %v B %v D %q", seed, len(phases), eps[0].Primary, eps[1].Primary, eps[3].FailReason)
		}
		if !strings.Contains(plan.Coverage, "3 of 3") {
			t.Fatal(plan.Coverage)
		}
	}
	// a primary already paged in an earlier phase is not worth seeking again
	done := []*PlanEP{{Primary: []UserRef{ann}, Users: []UserRef{ann}}}
	one := []*PlanEP{{EPID: "A", Name: "A"}}
	if _, err := schedulePhases(&Plan{}, one, done, slots, spans, 2, 20, 0); err != nil || one[0].Primary[0] != bob {
		t.Fatal(err, one[0].Primary)
	}
}

func TestScheduleRandomNeverOverlaps(t *testing.T) {
	var slots []slot
	for i := 0; i < 60; i++ {
		at := day(4, 0, 0).Add(time.Duration(i) * slotStep)
		slots = append(slots, slot{at, at.Add(slotGrace)})
	}
	spans := map[string][]onCallSpan{}
	var eps []*PlanEP
	for i := 0; i < 150; i++ {
		id := fmt.Sprint("E", i)
		eps = append(eps, &PlanEP{EPID: id, Name: id})
		for d := 0; d < 5; d++ {
			u := UserRef{ID: fmt.Sprint("u", (i*7+d*13)%90)}
			spans[id] = append(spans[id], onCallSpan{u, 1, day(4+d, 0, 0), day(5+d, 0, 0)})
		}
	}
	phases, err := schedulePhases(&Plan{Seed: 1}, eps, nil, slots, spans, 1, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*PlanEP{}
	for _, e := range eps {
		by[e.EPID] = e
	}
	planned := 0
	for _, p := range phases {
		seen := map[string]bool{}
		if len(p.EPIDs) > 20 {
			t.Fatal("phase too big")
		}
		for _, id := range p.EPIDs {
			planned++
			now, _ := usersBetween(spans[id], *p.PlannedStart, p.StartBy.Add(slotRun))
			for _, u := range now {
				if seen[u.ID] {
					t.Fatalf("phase %d pages %s twice", p.Number, u.ID)
				}
				seen[u.ID] = true
			}
		}
	}
	if planned != 150 {
		t.Fatal(planned)
	}
	if _, err := schedulePhases(&Plan{Seed: 1}, eps, nil, slots[:2], spans, 1, 20, 0); err == nil || !strings.Contains(err.Error(), "do not fit") {
		t.Fatal("expected a does-not-fit error, got", err)
	}
}

func TestScheduledDrillStartsOnlyInItsSlot(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	now := day(1, 8, 0)
	e.now = func() time.Time { return now }
	req := testRequest
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-04-2027", Windows: []string{"01-04-2027 09:00-11:00"}}
	ctx := context.Background()
	if err := e.CreatePlan(ctx, req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if len(d.Phases) != 1 || !d.Phases[0].PlannedStart.Equal(day(4, 9, 0)) {
		t.Fatalf("%+v", d.Phases)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{day(4, 8, 59), day(4, 9, 31)} {
		now = at
		if err := e.StartPhase(ctx); err == nil || m.writes() != 0 {
			t.Fatal("started outside the slot at", at)
		}
	}
	// missed: re-planning needs a later window, then approval again
	if e.Replan(ctx) == nil {
		t.Fatal("re-planned into a window that has passed")
	}
	later := &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-05-2027", Windows: []string{"01-05-2027 09:00-11:00"}}
	if err := e.Replan(ctx, later); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusAwaiting || d.Config.Schedule.EndDate != "01-05-2027" {
		t.Fatal(d.Status, d.Config.Schedule)
	}
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	now = day(5, 9, 10)
	start(t, e)
}

func TestMissedSlotCanStartLate(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	now := day(1, 8, 0)
	e.now = func() time.Time { return now }
	req := testRequest
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-04-2027", Windows: []string{"01-04-2027 09:00-11:00"}}
	ctx := context.Background()
	if err := e.CreatePlan(ctx, req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	// the override is for a missed slot only: a slot not open yet still waits
	now = day(4, 8, 59)
	if err := e.StartPhaseLate(ctx); err == nil || m.writes() != 0 {
		t.Fatal("started before the slot opened")
	}
	now = day(4, 9, 31)
	if err := e.StartPhase(ctx); err == nil {
		t.Fatal("a normal start must still refuse a missed slot")
	}
	if err := e.StartPhaseLate(ctx); err != nil {
		t.Fatal(err)
	}
	if !d.Phases[0].LateStart || d.Phases[0].StartedAt == nil || !d.Phases[0].StartedAt.Equal(now) || d.Status != StatusApproved {
		t.Fatalf("%+v %s", d.Phases[0], d.Status)
	}
	a, err := e.store.AuditEntries()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range a {
		found = found || (x.Action == "phase start" && strings.Contains(x.Detail, "started late"))
	}
	if !found {
		t.Fatal("the late start was not audited")
	}
}

func TestEarlyStartOnlyBeforeTheSlot(t *testing.T) {
	m := twoEPs(t)
	e := testEngine(t, m, t.TempDir())
	now := day(1, 8, 0)
	e.now = func() time.Time { return now }
	req := testRequest
	req.Schedule = &Schedule{Mode: ScheduleExact, StartDate: "01-04-2027", EndDate: "01-04-2027", Windows: []string{"01-04-2027 09:00-11:00"}}
	ctx := context.Background()
	if err := e.CreatePlan(ctx, req); err != nil {
		t.Fatal(err)
	}
	d := e.active()
	if err := e.Approve(d.Plan.Seed, true); err != nil {
		t.Fatal(err)
	}
	if err := e.StartPhase(ctx); err == nil {
		t.Fatal("a normal start must still wait for the slot")
	}
	now = day(4, 9, 31) // missed: the early override does not apply
	if err := e.StartPhaseEarly(ctx); err == nil || m.writes() != 0 {
		t.Fatal("early override started a missed slot")
	}
	now = day(4, 8, 30)
	if err := e.StartPhaseEarly(ctx); err != nil {
		t.Fatal(err)
	}
	if !d.Phases[0].EarlyStart || d.Phases[0].LateStart || d.Status != StatusApproved {
		t.Fatalf("%+v %s", d.Phases[0], d.Status)
	}
}
