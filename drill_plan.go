package main

// Phase planning: split EPs into phases of at most phaseSize such that no user
// appears in two EPs of one phase.

import (
	crand "crypto/rand"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"
)

const (
	phaseSize    = 20
	planAttempts = 600
	planBudget   = 4 * time.Second
	maxNoteLines = 25
)

func newSeed() uint64 {
	var b [8]byte
	if _, err := crand.Read(b[:]); err != nil {
		return uint64(time.Now().UnixNano())
	}
	return binary.LittleEndian.Uint64(b[:])
}

// conflictGraph links EPs (by index) that share at least one user.
func conflictGraph(users [][]string) []map[int]bool {
	g := make([]map[int]bool, len(users))
	byUser := map[string][]int{}
	for i, us := range users {
		g[i] = map[int]bool{}
		for _, u := range us {
			byUser[u] = append(byUser[u], i)
		}
	}
	for _, eps := range byUser {
		for _, a := range eps {
			for _, b := range eps {
				if a != b {
					g[a][b] = true
				}
			}
		}
	}
	return g
}

type partition struct {
	g     []map[int]bool
	size  int
	bins  [][]int
	where []int
}

func (p *partition) fits(x, b int) bool {
	if len(p.bins[b]) >= p.size {
		return false
	}
	for _, m := range p.bins[b] {
		if p.g[x][m] {
			return false
		}
	}
	return true
}

func (p *partition) put(x, b int) {
	p.bins[b] = append(p.bins[b], x)
	p.where[x] = b
}

func (p *partition) take(x int) {
	b := p.bins[p.where[x]]
	for i, m := range b {
		if m == x {
			p.bins[p.where[x]] = append(b[:i], b[i+1:]...)
			break
		}
	}
	p.where[x] = -1
}

// construct places EPs one by one, most constrained first, into the fullest
// phase that accepts it. With saturation set, "most constrained" means blocked
// from the most phases so far (DSATUR); otherwise most conflicts, jittered.
func construct(g []map[int]bool, size int, r *rand.Rand, saturation bool) *partition {
	n := len(g)
	p := &partition{g: g, size: size, where: make([]int, n)}
	order := r.Perm(n)
	jitter := make([]float64, n)
	for i := range jitter {
		p.where[i] = -1
		jitter[i] = float64(len(g[i])) * (1 + 0.3*r.Float64())
	}
	if !saturation {
		sort.SliceStable(order, func(i, j int) bool { return jitter[order[i]] > jitter[order[j]] })
	}
	blocked := make([]map[int]bool, n)
	for i := range blocked {
		blocked[i] = map[int]bool{}
	}
	for k := 0; k < n; k++ {
		x := -1
		if saturation {
			for _, c := range order {
				if p.where[c] >= 0 {
					continue
				}
				if x < 0 || len(blocked[c]) > len(blocked[x]) || (len(blocked[c]) == len(blocked[x]) && len(g[c]) > len(g[x])) {
					x = c
				}
			}
		} else {
			x = order[k]
		}
		best := -1
		ties := 0
		for b := range p.bins {
			if !p.fits(x, b) {
				continue
			}
			switch {
			case best < 0 || len(p.bins[b]) > len(p.bins[best]):
				best, ties = b, 1
			case len(p.bins[b]) == len(p.bins[best]):
				ties++
				if r.IntN(ties) == 0 {
					best = b
				}
			}
		}
		if best < 0 {
			p.bins = append(p.bins, nil)
			best = len(p.bins) - 1
		}
		p.put(x, best)
		for nb := range g[x] {
			blocked[nb][best] = true
		}
	}
	return p
}

// improve moves EPs from smaller phases into fuller ones, directly or by first
// shifting the single conflicting EP elsewhere. Every accepted move raises the
// sum of squared phase sizes, so it terminates.
func (p *partition) improve(r *rand.Rand, deadline time.Time) {
	for changed := true; changed && time.Now().Before(deadline); {
		changed = false
		for _, x := range r.Perm(len(p.where)) {
			a := p.where[x]
			for _, b := range r.Perm(len(p.bins)) {
				la, lb := len(p.bins[a]), len(p.bins[b])
				if a == b || lb < la || lb == 0 {
					continue
				}
				var clash []int
				for _, m := range p.bins[b] {
					if p.g[x][m] {
						clash = append(clash, m)
					}
				}
				if len(clash) == 0 && lb < p.size {
					p.take(x)
					p.put(x, b)
					changed = true
					break
				}
				if len(clash) > 1 {
					continue
				}
				// one EP y in the way (or, for a full phase, any y): move y out
				ys := clash
				if len(clash) == 0 {
					ys = append([]int(nil), p.bins[b]...)
				}
				moved := false
				for _, y := range ys {
					for _, c := range r.Perm(len(p.bins)) {
						lc := len(p.bins[c])
						// a shrinks by one, c grows by one, b is unchanged
						if c == b || c == a || lc == 0 || lc < la || !p.fits(y, c) {
							continue
						}
						p.take(x)
						p.take(y)
						p.put(y, c)
						p.put(x, b)
						moved = true
						break
					}
					if moved {
						break
					}
				}
				if moved {
					changed = true
					break
				}
			}
		}
	}
}

type planScore struct{ phases, full, spread int }

func (a planScore) better(b planScore) bool {
	if a.phases != b.phases {
		return a.phases < b.phases
	}
	if a.full != b.full {
		return a.full > b.full
	}
	return a.spread < b.spread
}

func scoreBins(bins [][]int, size int) planScore {
	s := planScore{phases: len(bins)}
	lo, hi := 1<<30, 0
	for _, b := range bins {
		if len(b) == size {
			s.full++
		}
		lo, hi = min(lo, len(b)), max(hi, len(b))
	}
	if len(bins) > 0 {
		s.spread = hi - lo
	}
	return s
}

// partitionEPs returns the best partition found, largest phases first. The
// search is randomized with restarts; among equally good results one is chosen
// uniformly at random.
func partitionEPs(users [][]string, size int, seed uint64) [][]int {
	n := len(users)
	if n == 0 {
		return nil
	}
	g := conflictGraph(users)
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	ideal := planScore{phases: (n + size - 1) / size, full: n / size}
	deadline := time.Now().Add(planBudget)
	var best [][]int
	var bestScore planScore
	ties := 0
	for i := 0; i < planAttempts && (i == 0 || time.Now().Before(deadline)); i++ {
		p := construct(g, size, r, i%2 == 0)
		p.improve(r, deadline)
		var bins [][]int
		for _, b := range p.bins {
			if len(b) > 0 {
				bins = append(bins, b)
			}
		}
		s := scoreBins(bins, size)
		switch {
		case best == nil || s.better(bestScore):
			best, bestScore, ties = bins, s, 1
		case !bestScore.better(s):
			ties++
			if r.IntN(ties) == 0 {
				best = bins
			}
		}
		if bestScore.phases == ideal.phases && bestScore.full == ideal.full {
			break
		}
	}
	r.Shuffle(len(best), func(i, j int) { best[i], best[j] = best[j], best[i] })
	sort.SliceStable(best, func(i, j int) bool { return len(best[i]) > len(best[j]) })
	return best
}

// shortPhaseNotes explains, for each phase under size, why the EPs planned in
// other phases could not be added to it.
func shortPhaseNotes(eps []*PlanEP, phases [][]*PlanEP, first, size int) []string {
	var notes []string
	total := 0
	for _, p := range phases {
		total += len(p)
	}
	for i, ph := range phases {
		if len(ph) >= size {
			continue
		}
		num := first + i
		holder := map[string]*PlanEP{}
		in := map[*PlanEP]bool{}
		for _, e := range ph {
			in[e] = true
			for _, u := range e.Users {
				holder[u.ID] = e
			}
		}
		var lines []string
		free := 0
		for _, other := range phases {
			for _, e := range other {
				if in[e] {
					continue
				}
				var order []*PlanEP
				shared := map[*PlanEP][]string{}
				for _, u := range e.Users {
					if h := holder[u.ID]; h != nil {
						if shared[h] == nil {
							order = append(order, h)
						}
						shared[h] = append(shared[h], u.Name)
					}
				}
				if len(order) == 0 {
					free++
					continue
				}
				var parts []string
				for _, h := range order {
					parts = append(parts, fmt.Sprintf("%q (shared: %s)", h.Name, strings.Join(shared[h], ", ")))
				}
				lines = append(lines, fmt.Sprintf("Phase %d: %q conflicts with %s", num, e.Name, strings.Join(parts, "; ")))
			}
		}
		head := fmt.Sprintf("Phase %d has %d of %d EPs.", num, len(ph), size)
		switch {
		case total == len(ph):
			head += " No other EPs remain."
		case free == 0:
			head += " Every other EP shares a user with an EP in this phase."
		case total%size != 0 && len(ph) == total%size:
			head += fmt.Sprintf(" It holds the remainder of %d EPs; %d compatible EPs would only move the shortfall to another phase.", total, free)
		default:
			head += fmt.Sprintf(" %d EPs have no conflict with it, but moving one would only shift the shortfall to its current phase; the search found no better split.", free)
		}
		notes = append(notes, head)
		if len(lines) > maxNoteLines {
			lines = append(lines[:maxNoteLines], fmt.Sprintf("Phase %d: … and %d more conflicting EPs", num, len(lines)-maxNoteLines))
		}
		notes = append(notes, lines...)
	}
	return notes
}

// assignPhases plans the given EPs (those without a fail reason) into phases
// numbered from first. EPs without on-call users are marked failed. It returns
// the EP IDs per phase.
func assignPhases(plan *Plan, eps []*PlanEP, first, size int) [][]string {
	var ok []*PlanEP
	for _, e := range eps {
		e.Phase = 0
		if len(e.Users) == 0 && e.FailReason == "" {
			e.FailReason = reasonNoOncalls
		}
		if e.FailReason == "" {
			ok = append(ok, e)
		}
	}
	users := make([][]string, len(ok))
	for i, e := range ok {
		for _, u := range e.Users {
			users[i] = append(users[i], u.ID)
		}
	}
	var phases [][]*PlanEP
	var ids [][]string
	for i, bin := range partitionEPs(users, size, plan.Seed) {
		var ph []*PlanEP
		for _, x := range bin {
			ph = append(ph, ok[x])
		}
		sort.Slice(ph, func(a, b int) bool { return ph[a].Name < ph[b].Name })
		var id []string
		for _, e := range ph {
			e.Phase = first + i
			id = append(id, e.EPID)
		}
		phases = append(phases, ph)
		ids = append(ids, id)
	}
	plan.Notes = shortPhaseNotes(eps, phases, first, size)
	return ids
}
