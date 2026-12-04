package main

// Scheduled drills: turn a date range and time windows into phase slots, then
// place each escalation policy in a slot so that nobody is in two policies of one
// phase and as many different responders as possible are reached over the drill.

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

const (
	ScheduleAllDay = "24x7"
	ScheduleWeekly = "weekly"
	ScheduleExact  = "exact"

	slotRun      = drillWait        // from paging to review
	slotStep     = 2 * time.Hour    // run plus review and cleanup
	slotGrace    = 30 * time.Minute // how late a phase may start
	slotMinGrace = 10 * time.Minute
	maxRangeDays = 90
)

// Schedule says when phases may run. A drill without one is started any time.
type Schedule struct {
	Mode      string   `json:"mode"` // "", "24x7", "weekly" or "exact"
	StartDate string   `json:"start_date"`
	EndDate   string   `json:"end_date"`
	TimeZone  string   `json:"time_zone"`
	Days      []int    `json:"days"`    // weekly: 0 = Sunday
	Ranges    []string `json:"ranges"`  // weekly: "HH:MM-HH:MM"
	Windows   []string `json:"windows"` // exact: "MM-DD-YYYY HH:MM-HH:MM"
}

type slot struct{ start, latest time.Time }

// end is when a phase started as late as allowed gets reviewed.
func (s slot) end() time.Time { return s.latest.Add(slotRun) }

func clock(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "24:00" {
		return 24 * time.Hour, nil
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, fmt.Errorf("invalid time %q: use 24-hour HH:MM", v)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// onDay applies "HH:MM-HH:MM" to a date; an end at or before the start is on the
// following day.
func onDay(day time.Time, v string) (span, error) {
	a, b, ok := strings.Cut(v, "-")
	if !ok {
		return span{}, fmt.Errorf("invalid time range %q: use HH:MM-HH:MM", v)
	}
	from, err := clock(a)
	if err != nil {
		return span{}, err
	}
	to, err := clock(b)
	if err != nil {
		return span{}, err
	}
	if to <= from {
		to += 24 * time.Hour
	}
	// build wall-clock times so that daylight saving changes do not shift them
	at := func(d time.Duration) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), 0, int(d/time.Minute), 0, 0, day.Location())
	}
	s := span{at(from), at(to)}
	if s.e.Sub(s.s) < slotRun {
		return span{}, fmt.Errorf("time range %q is shorter than the %d minutes a phase needs", v, int(slotRun.Minutes()))
	}
	return s, nil
}

// spans returns the allowed time as merged, ordered spans.
func (sc *Schedule) spans() ([]span, error) {
	loc, err := time.LoadLocation(sc.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("invalid time zone %q", sc.TimeZone)
	}
	first, err := parseDate(sc.StartDate, loc)
	if err != nil {
		return nil, fmt.Errorf("start date: %w", err)
	}
	last, err := parseDate(sc.EndDate, loc)
	if err != nil {
		return nil, fmt.Errorf("end date: %w", err)
	}
	if last.Before(first) {
		return nil, errors.New("the end date is before the start date")
	}
	if last.After(first.AddDate(0, 0, maxRangeDays-1)) {
		return nil, fmt.Errorf("the date range may cover at most %d days", maxRangeDays)
	}
	end := last.AddDate(0, 0, 1)
	var out []span
	switch sc.Mode {
	case ScheduleAllDay:
		out = []span{{first, end}}
	case ScheduleWeekly:
		on := map[time.Weekday]bool{}
		for _, d := range sc.Days {
			on[time.Weekday(d)] = true
		}
		if len(on) == 0 {
			return nil, errors.New("choose at least one day of the week")
		}
		if len(cleanList(sc.Ranges)) == 0 {
			return nil, errors.New("enter at least one time range, such as 09:00-17:00")
		}
		for day := first; day.Before(end); day = day.AddDate(0, 0, 1) {
			if !on[day.Weekday()] {
				continue
			}
			for _, r := range cleanList(sc.Ranges) {
				s, err := onDay(day, r)
				if err != nil {
					return nil, err
				}
				out = append(out, s)
			}
		}
	case ScheduleExact:
		for _, w := range cleanList(sc.Windows) {
			date, times, ok := strings.Cut(w, " ")
			if !ok {
				return nil, fmt.Errorf("invalid window %q: use MM-DD-YYYY HH:MM-HH:MM", w)
			}
			day, err := parseDate(date, loc)
			if err != nil {
				return nil, err
			}
			if day.Before(first) || !day.Before(end) {
				return nil, fmt.Errorf("window %q is outside the start and end dates", w)
			}
			s, err := onDay(day, strings.TrimSpace(times))
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
	default:
		return nil, fmt.Errorf("unknown schedule mode %q", sc.Mode)
	}
	return mergeSpans(out), nil
}

// slots cuts the allowed time into phase slots that have not yet been missed.
func (sc *Schedule) slots(now time.Time) ([]slot, error) {
	spans, err := sc.spans()
	if err != nil {
		return nil, err
	}
	var out []slot
	for _, w := range spans {
		for at := w.s; !at.Add(slotRun).After(w.e); at = at.Add(slotStep) {
			latest := at.Add(slotGrace)
			if fits := w.e.Add(-slotRun); fits.Before(latest) {
				latest = fits
			}
			if min := at.Add(slotMinGrace); latest.Before(min) {
				latest = min
			}
			if latest.After(now) {
				out = append(out, slot{at, latest})
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the schedule has no time left for a phase: check the dates and time windows")
	}
	return out, nil
}

func (sc *Schedule) String() string {
	if sc == nil || sc.Mode == "" {
		return "No schedule"
	}
	days := []string{}
	for _, d := range sc.Days {
		days = append(days, time.Weekday((d%7 + 7) % 7).String()[:3])
	}
	detail := "24x7"
	switch sc.Mode {
	case ScheduleWeekly:
		detail = strings.Join(days, ", ") + " " + strings.Join(cleanList(sc.Ranges), ", ")
	case ScheduleExact:
		detail = strings.Join(cleanList(sc.Windows), "; ")
	}
	return fmt.Sprintf("%s to %s, %s (%s)", sc.StartDate, sc.EndDate, detail, sc.TimeZone)
}

// ---- placement ----

// seat is who a policy would page if it ran in a particular slot.
type seat struct{ users, primary []int }

type schedProblem struct {
	seats []map[int]seat // per EP: slot index -> seat; absent when nobody is on call
	nUser int
	size  int
	// responders already paged by phases that have run
	donePrimary, doneAll []int
}

type schedState struct {
	p       *schedProblem
	where   []int         // per EP, -1 when not placed
	bins    map[int][]int // slot -> EPs
	busy    map[int]map[int]bool
	primary []int // per user, how many EPs reach them
	all     []int
	nPri    int // distinct primary responders
	nAll    int
	placed  int
}

func newSchedState(p *schedProblem) *schedState {
	s := &schedState{p: p, where: make([]int, len(p.seats)), bins: map[int][]int{}, busy: map[int]map[int]bool{},
		primary: make([]int, p.nUser), all: make([]int, p.nUser)}
	for i := range s.where {
		s.where[i] = -1
	}
	for _, u := range p.donePrimary {
		if s.primary[u]++; s.primary[u] == 1 {
			s.nPri++
		}
	}
	for _, u := range p.doneAll {
		if s.all[u]++; s.all[u] == 1 {
			s.nAll++
		}
	}
	return s
}

func (s *schedState) fits(x, t int) bool {
	if len(s.bins[t]) >= s.p.size {
		return false
	}
	for _, u := range s.p.seats[x][t].users {
		if s.busy[t][u] {
			return false
		}
	}
	return true
}

func (s *schedState) put(x, t int) {
	st := s.p.seats[x][t]
	s.where[x] = t
	s.bins[t] = append(s.bins[t], x)
	if s.busy[t] == nil {
		s.busy[t] = map[int]bool{}
	}
	for _, u := range st.users {
		s.busy[t][u] = true
		if s.all[u]++; s.all[u] == 1 {
			s.nAll++
		}
	}
	for _, u := range st.primary {
		if s.primary[u]++; s.primary[u] == 1 {
			s.nPri++
		}
	}
	s.placed++
}

func (s *schedState) take(x int) {
	t := s.where[x]
	st := s.p.seats[x][t]
	b := s.bins[t]
	for i, m := range b {
		if m == x {
			s.bins[t] = append(b[:i:i], b[i+1:]...)
			break
		}
	}
	if len(s.bins[t]) == 0 {
		delete(s.bins, t)
	}
	for _, u := range st.users {
		delete(s.busy[t], u)
		if s.all[u]--; s.all[u] == 0 {
			s.nAll--
		}
	}
	for _, u := range st.primary {
		if s.primary[u]--; s.primary[u] == 0 {
			s.nPri--
		}
	}
	s.where[x] = -1
	s.placed--
}

// choice ranks a slot for one EP: new primary responders, then new responders at
// any level, then an already used (and fuller) phase, then the earlier slot.
type choice struct{ pri, all, size, slot int }

func (a choice) better(b choice) bool {
	switch {
	case a.pri != b.pri:
		return a.pri > b.pri
	case a.all != b.all:
		return a.all > b.all
	case a.size != b.size:
		return a.size > b.size
	}
	return a.slot < b.slot
}

func (s *schedState) best(x int, slots []int, onlyOpen bool) (choice, bool) {
	var top choice
	found := false
	for _, t := range slots {
		if (onlyOpen && len(s.bins[t]) == 0) || !s.fits(x, t) {
			continue
		}
		st := s.p.seats[x][t]
		c := choice{size: len(s.bins[t]), slot: t}
		for _, u := range st.primary {
			if s.primary[u] == 0 {
				c.pri++
			}
		}
		for _, u := range st.users {
			if s.all[u] == 0 {
				c.all++
			}
		}
		if !found || c.better(top) {
			top, found = c, true
		}
	}
	return top, found
}

type schedScore struct{ placed, pri, all, phases int }

func (a schedScore) better(b schedScore) bool {
	switch {
	case a.placed != b.placed:
		return a.placed > b.placed
	case a.pri != b.pri:
		return a.pri > b.pri
	case a.all != b.all:
		return a.all > b.all
	}
	return a.phases < b.phases
}

func (s *schedState) score() schedScore { return schedScore{s.placed, s.nPri, s.nAll, len(s.bins)} }

func (s *schedState) openSlots() []int {
	var out []int
	for t := range s.bins {
		out = append(out, t)
	}
	sort.Ints(out)
	return out
}

// shrink empties phases whose members all fit elsewhere without losing anyone.
func (s *schedState) shrink(slots [][]int) {
	order := s.openSlots()
	sort.SliceStable(order, func(i, j int) bool { return len(s.bins[order[i]]) < len(s.bins[order[j]]) })
	for _, t := range order {
		members := append([]int(nil), s.bins[t]...)
		if len(members) == 0 {
			continue
		}
		before := s.score()
		for _, x := range members {
			s.take(x)
		}
		var moved []int
		for _, x := range members {
			var other []int
			for _, u := range slots[x] {
				if u != t {
					other = append(other, u)
				}
			}
			c, ok := s.best(x, other, true)
			if !ok {
				break
			}
			s.put(x, c.slot)
			moved = append(moved, x)
		}
		if len(moved) == len(members) && s.score().better(before) {
			continue
		}
		for _, x := range moved {
			s.take(x)
		}
		for _, x := range members {
			s.put(x, t)
		}
	}
}

// solveSchedule returns the slot index of each EP (-1 when it could not be
// placed), from the best of several randomized attempts.
func solveSchedule(p *schedProblem, seed uint64) []int {
	n := len(p.seats)
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	slots := make([][]int, n) // the slots each EP can use, in time order
	users := make([][]string, n)
	for x, m := range p.seats {
		seen := map[int]bool{}
		for t, st := range m {
			slots[x] = append(slots[x], t)
			for _, u := range st.users {
				if !seen[u] {
					seen[u] = true
					users[x] = append(users[x], fmt.Sprint(u))
				}
			}
		}
		sort.Ints(slots[x])
	}
	g := conflictGraph(users)
	var best []int
	var bestScore schedScore
	deadline := time.Now().Add(planBudget)
	stale := 0
	for i := 0; i < planAttempts && stale < 40 && (i == 0 || time.Now().Before(deadline)); i++ {
		s := newSchedState(p)
		order := r.Perm(n)
		weight := make([]float64, n)
		for x := range weight {
			weight[x] = float64(1+len(g[x])) / float64(1+len(slots[x])) * (1 + 0.5*r.Float64())
		}
		sort.SliceStable(order, func(a, b int) bool { return weight[order[a]] > weight[order[b]] })
		for _, x := range order {
			if c, ok := s.best(x, slots[x], false); ok {
				s.put(x, c.slot)
			}
		}
		// move EPs, one at a time, to where they add the most
		for pass := 0; pass < 8; pass++ {
			changed := false
			for _, x := range r.Perm(n) {
				old := s.where[x]
				if old >= 0 {
					s.take(x)
				}
				c, ok := s.best(x, slots[x], false)
				if !ok {
					continue
				}
				if old >= 0 && s.fits(x, old) {
					// stay unless the move is a real gain
					was, _ := s.best(x, []int{old}, false)
					if c.pri == was.pri && c.all == was.all && c.size <= was.size {
						c = was
					}
				}
				s.put(x, c.slot)
				changed = changed || c.slot != old
			}
			if !changed {
				break
			}
		}
		s.shrink(slots)
		if sc := s.score(); best == nil || sc.better(bestScore) {
			best, bestScore, stale = append([]int(nil), s.where...), sc, 0
		} else {
			stale++
		}
	}
	return best
}

// ---- building the phases ----

// onCallSpan is one stretch during which a user could be paged by a policy. A
// zero start or end means no limit.
type onCallSpan struct {
	user       UserRef
	level      int
	start, end time.Time
}

func (o onCallSpan) overlaps(from, to time.Time) bool {
	return (o.start.IsZero() || o.start.Before(to)) && (o.end.IsZero() || o.end.After(from))
}

// usersBetween lists who could be paged in a period, and who is at level 1.
func usersBetween(spans []onCallSpan, from, to time.Time) (all, primary []UserRef) {
	a, p := map[string]UserRef{}, map[string]UserRef{}
	for _, o := range spans {
		if o.overlaps(from, to) {
			a[o.user.ID] = o.user
			if o.level == 1 {
				p[o.user.ID] = o.user
			}
		}
	}
	return sortUsers(a), sortUsers(p)
}

func sortUsers(m map[string]UserRef) []UserRef {
	var out []UserRef
	for _, u := range m {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+out[i].ID < out[j].Name+out[j].ID })
	return out
}

// schedulePhases places eps into slots, filling in each EP's phase and on-calls.
// done lists the EPs of phases that already ran, whose responders count as
// reached. Every EP with somebody on call is placed, or an error is returned.
func schedulePhases(plan *Plan, eps, done []*PlanEP, slots []slot, spans map[string][]onCallSpan, first, size int) ([]*Phase, error) {
	index := map[string]int{}
	var names []UserRef
	num := func(u UserRef) int {
		i, ok := index[u.ID]
		if !ok {
			i = len(names)
			index[u.ID] = i
			names = append(names, u)
		}
		return i
	}
	nums := func(us []UserRef) []int {
		var out []int
		for _, u := range us {
			out = append(out, num(u))
		}
		return out
	}
	prob := &schedProblem{size: size}
	for _, d := range done {
		prob.donePrimary = append(prob.donePrimary, nums(d.Primary)...)
		prob.doneAll = append(prob.doneAll, nums(d.Users)...)
	}
	var ok []*PlanEP
	possiblePri, possibleAll := map[int]bool{}, map[int]bool{}
	for _, u := range prob.donePrimary {
		possiblePri[u] = true
	}
	for _, u := range prob.doneAll {
		possibleAll[u] = true
	}
	for _, e := range eps {
		e.Phase, e.Users, e.Primary = 0, nil, nil
		if e.FailReason != "" {
			continue
		}
		seats := map[int]seat{}
		for t, s := range slots {
			all, primary := usersBetween(spans[e.EPID], s.start, s.end())
			if len(all) == 0 {
				continue
			}
			st := seat{nums(all), nums(primary)}
			seats[t] = st
			for _, u := range st.users {
				possibleAll[u] = true
			}
			for _, u := range st.primary {
				possiblePri[u] = true
			}
		}
		if len(seats) == 0 {
			e.FailReason = reasonNoOncalls
			continue
		}
		ok = append(ok, e)
		prob.seats = append(prob.seats, seats)
	}
	prob.nUser = len(names)
	where := solveSchedule(prob, plan.Seed)
	var missing []string
	bins := map[int][]int{}
	for x, t := range where {
		if t < 0 {
			missing = append(missing, ok[x].Name)
		} else {
			bins[t] = append(bins[t], x)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		shown := missing
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return nil, fmt.Errorf("%d of %d escalation policies do not fit in the %d available time slots (for example: %s). Extend the end date or add time windows",
			len(missing), len(ok), len(slots), strings.Join(shown, ", "))
	}
	var used []int
	for t := range bins {
		used = append(used, t)
	}
	sort.Ints(used)
	var phases []*Phase
	reachedPri, reachedAll := map[int]bool{}, map[int]bool{}
	for _, u := range prob.donePrimary {
		reachedPri[u] = true
	}
	for _, u := range prob.doneAll {
		reachedAll[u] = true
	}
	for i, t := range used {
		s := slots[t]
		var in []*PlanEP
		for _, x := range bins[t] {
			e := ok[x]
			e.Phase = first + i
			e.Users, e.Primary = usersBetween(spans[e.EPID], s.start, s.end())
			for _, u := range prob.seats[x][t].users {
				reachedAll[u] = true
			}
			for _, u := range prob.seats[x][t].primary {
				reachedPri[u] = true
			}
			in = append(in, e)
		}
		sort.Slice(in, func(a, b int) bool { return in[a].Name < in[b].Name })
		start, latest := s.start, s.latest
		ph := &Phase{Number: first + i, Status: PhasePending, Items: []*Item{}, PlannedStart: &start, StartBy: &latest}
		for _, e := range in {
			ph.EPIDs = append(ph.EPIDs, e.EPID)
		}
		phases = append(phases, ph)
	}
	plan.Notes = nil
	plan.Coverage = fmt.Sprintf("Unique level 1 responders: %d of %d on call at level 1 in the allowed time. All levels: %d of %d.",
		len(reachedPri), len(possiblePri), len(reachedAll), len(possibleAll))
	return phases, nil
}
