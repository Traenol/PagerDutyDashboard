package main

// Scheduled drills: turn a date range and time windows into phase slots, then
// place each escalation policy in a slot. Nobody is put in two policies of one
// phase unless the schedule leaves no other way; then the overlap is kept to
// higher escalation levels where possible. After that, the plan reaches as many
// different responders as possible over the drill.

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
type seat struct{ users, primary, higher []int }

func newSeat(users, primary []int) seat {
	l1 := map[int]bool{}
	for _, u := range primary {
		l1[u] = true
	}
	st := seat{users: users, primary: primary}
	for _, u := range users {
		if !l1[u] {
			st.higher = append(st.higher, u)
		}
	}
	return st
}

// overlapCost counts extra pages within phases: someone reached by k policies of
// one phase counts k-1, filed under the lowest level involved. Level 1 overlaps
// are the worst, then level 1 with a higher level, then higher levels only.
type overlapCost struct{ l1, mixed, higher int }

func (a overlapCost) less(b overlapCost) bool {
	switch {
	case a.l1 != b.l1:
		return a.l1 < b.l1
	case a.mixed != b.mixed:
		return a.mixed < b.mixed
	}
	return a.higher < b.higher
}

func (a overlapCost) plus(b overlapCost, sign int) overlapCost {
	return overlapCost{a.l1 + sign*b.l1, a.mixed + sign*b.mixed, a.higher + sign*b.higher}
}

// userCost is the overlap of one person reached by p policies at level 1 and h
// policies at higher levels only, within one phase.
func userCost(p, h int) overlapCost {
	switch {
	case p+h <= 1:
		return overlapCost{}
	case p >= 1:
		return overlapCost{l1: p - 1, mixed: h}
	}
	return overlapCost{higher: h - 1}
}

type schedProblem struct {
	seats []map[int]seat // per EP: slot index -> seat; absent when nobody is on call
	nUser int
	size  int
	// phases, when set, is exactly how many phases to use, spread evenly
	phases int
	// responders already paged by phases that have run
	donePrimary, doneAll []int
}

type schedState struct {
	p       *schedProblem
	where   []int               // per EP, -1 when not placed
	bins    map[int][]int       // slot -> EPs
	pc, hc  map[int]map[int]int // slot -> user -> policies reaching them at level 1 / higher only
	primary []int               // per user, how many EPs reach them at level 1
	all     []int
	nPri    int // distinct primary responders
	nAll    int
	placed  int
	cost    overlapCost
}

func newSchedState(p *schedProblem) *schedState {
	s := &schedState{p: p, where: make([]int, len(p.seats)), bins: map[int][]int{}, pc: map[int]map[int]int{}, hc: map[int]map[int]int{},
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

// fits only checks the phase size: overlaps are allowed but costed.
func (s *schedState) fits(x, t int) bool { return len(s.bins[t]) < s.p.size }

// delta is the change in overlap from putting x in slot t.
func (s *schedState) delta(x, t int) overlapCost {
	var d overlapCost
	st := s.p.seats[x][t]
	pc, hc := s.pc[t], s.hc[t]
	for _, u := range st.primary {
		d = d.plus(userCost(pc[u]+1, hc[u]), 1).plus(userCost(pc[u], hc[u]), -1)
	}
	for _, u := range st.higher {
		d = d.plus(userCost(pc[u], hc[u]+1), 1).plus(userCost(pc[u], hc[u]), -1)
	}
	return d
}

func (s *schedState) put(x, t int) {
	st := s.p.seats[x][t]
	s.cost = s.cost.plus(s.delta(x, t), 1)
	s.where[x] = t
	s.bins[t] = append(s.bins[t], x)
	if s.pc[t] == nil {
		s.pc[t], s.hc[t] = map[int]int{}, map[int]int{}
	}
	for _, u := range st.primary {
		s.pc[t][u]++
	}
	for _, u := range st.higher {
		s.hc[t][u]++
	}
	for _, u := range st.users {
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
	for _, u := range st.primary {
		s.pc[t][u]--
	}
	for _, u := range st.higher {
		s.hc[t][u]--
	}
	s.where[x] = -1
	s.cost = s.cost.plus(s.delta(x, t), -1) // delta of adding it back
	for _, u := range st.users {
		if s.all[u]--; s.all[u] == 0 {
			s.nAll--
		}
	}
	for _, u := range st.primary {
		if s.primary[u]--; s.primary[u] == 0 {
			s.nPri--
		}
	}
	s.placed--
}

// choice ranks a slot for one EP: least added overlap, then new primary
// responders, then new responders at any level, then an already used (and
// fuller) phase, then the earlier slot.
type choice struct {
	cost                 overlapCost
	bal                  int // spreading evenly: minus the phase's size, so emptier is better
	pri, all, size, slot int
}

func (a choice) better(b choice) bool {
	switch {
	case a.cost != b.cost:
		return a.cost.less(b.cost)
	case a.bal != b.bal:
		return a.bal > b.bal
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
		if s.p.phases > 0 && len(s.bins[t]) == 0 && len(s.bins) >= s.p.phases {
			continue // no more phases may be opened
		}
		st := s.p.seats[x][t]
		c := choice{cost: s.delta(x, t), size: len(s.bins[t]), slot: t}
		if s.p.phases > 0 {
			c.bal, c.size = -len(s.bins[t]), 0
		}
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

type schedScore struct {
	placed           int
	cost             overlapCost
	pri, all, phases int
}

func (a schedScore) better(b schedScore) bool {
	switch {
	case a.placed != b.placed:
		return a.placed > b.placed
	case a.cost != b.cost:
		return a.cost.less(b.cost)
	case a.pri != b.pri:
		return a.pri > b.pri
	case a.all != b.all:
		return a.all > b.all
	}
	return a.phases < b.phases
}

func (s *schedState) score() schedScore {
	n := len(s.bins)
	if s.p.phases > 0 {
		n = s.p.phases - n // as close to the requested count as possible
	}
	return schedScore{s.placed, s.cost, s.nPri, s.nAll, n}
}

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
					if c.cost == was.cost && c.pri == was.pri && c.all == was.all && c.size <= was.size {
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
		if p.phases == 0 {
			s.shrink(slots)
		}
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
// reached. Every EP with somebody on call is placed, with overlaps if there is
// no other way, or an error is returned when the slots cannot hold them all.
func schedulePhases(plan *Plan, eps, done []*PlanEP, slots []slot, spans map[string][]onCallSpan, first, size, phases int) ([]*Phase, error) {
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
			st := newSeat(nums(all), nums(primary))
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
	if phases > 0 {
		if err := checkPhaseCount(len(ok), phases, size); err != nil {
			return nil, err
		}
		if phases > len(slots) {
			return nil, fmt.Errorf("%d phases were requested but the schedule only has %d time slots: extend the end date or add time windows", phases, len(slots))
		}
		prob.phases, prob.size = phases, (len(ok)+phases-1)/phases
	}
	where := solveSchedule(prob, plan.Seed)
	var missing []*PlanEP
	bins := map[int][]int{}
	for x, t := range where {
		if t < 0 {
			missing = append(missing, ok[x])
		} else {
			bins[t] = append(bins[t], x)
		}
	}
	if len(missing) > 0 {
		// overlaps are allowed, so only the per-phase limit can leave policies out
		sort.Slice(missing, func(i, j int) bool {
			return missing[i].TeamName+missing[i].Name < missing[j].TeamName+missing[j].Name
		})
		var list []string
		for i, e := range missing {
			if i == 20 {
				list = append(list, fmt.Sprintf("and %d more", len(missing)-20))
				break
			}
			list = append(list, fmt.Sprintf("%s (%s)", e.Name, e.TeamName))
		}
		need := (len(ok) + size - 1) / size
		hint := fmt.Sprintf("%d policies need at least %d slots of %d, and the schedule has %d", len(ok), need, size, len(slots))
		if need <= len(slots) {
			hint = fmt.Sprintf("the slots in which these policies have anyone on call are already full (%d slots of %d for %d policies)", len(slots), size, len(ok))
		}
		return nil, fmt.Errorf("%d of %d escalation policies do not fit: %s. Each slot is 2 hours; extend the end date or add time windows. Not placed: %s",
			len(missing), len(ok), hint, strings.Join(list, "; "))
	}
	var used []int
	for t := range bins {
		used = append(used, t)
	}
	if phases > 0 && len(used) != phases {
		return nil, fmt.Errorf("the %d policies could only be spread over %d of the %d requested phases: they have nobody on call in enough of the time slots", len(ok), len(used), phases)
	}
	sort.Ints(used)
	var out []*Phase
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
		out = append(out, ph)
	}
	plan.Notes = nil
	plan.Coverage = fmt.Sprintf("Unique level 1 responders: %d of %d on call at level 1 in the allowed time. All levels: %d of %d.",
		len(reachedPri), len(possiblePri), len(reachedAll), len(possibleAll))
	return out, nil
}

// checkPhaseCount refuses a phase count and size that cannot hold n policies.
func checkPhaseCount(n, phases, size int) error {
	switch {
	case n == 0:
		return errors.New("no escalation policy has anyone on call to page")
	case phases > n:
		return fmt.Errorf("%d phases were requested but only %d escalation policies have anyone on call: use at most %d phases", phases, n, n)
	case n > phases*size:
		return fmt.Errorf("%d escalation policies do not fit in %d phases of %d (room for %d): use at least %d phases, or at least %d policies per phase",
			n, phases, size, phases*size, (n+size-1)/size, (n+phases-1)/phases)
	}
	return nil
}
