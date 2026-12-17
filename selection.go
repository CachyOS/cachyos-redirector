package main

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

const freshnessSlack = 2 * time.Second

type Candidate struct {
	Mirror   *Mirror
	Distance float64
	Weight   float64
	Chance   float64
	Reason   string
}

type Selection struct {
	Ordered  []Candidate
	Rejected []Candidate
	Fallback bool
}

func isRepoDBFile(file string) bool {
	file = strings.TrimSuffix(file, ".sig")
	return strings.HasSuffix(file, ".db") || strings.HasSuffix(file, ".files")
}

func (s *State) guardTime(repo, file string) time.Time {
	if isRepoDBFile(file) {
		return s.Newest[repo]
	}
	idx := s.Indexes[repo]
	if idx == nil {
		return time.Time{}
	}
	return idx.Files[strings.TrimSuffix(file, ".sig")].FirstSeen
}

func rejectReason(cfg *Config, m *Mirror, repo string, guard time.Time) string {
	if m.Disabled {
		return "disabled in config"
	}
	if m.Status == "error" {
		return "error"
	}
	if m.Unreachable.Load() {
		return "unreachable"
	}
	if m.AlwaysFresh {
		return ""
	}
	c, ok := m.Checks[repo]
	if !ok {
		return "no check for repo"
	}
	if c.Status == "error" || c.Lag == nil {
		return "error"
	}
	if c.Status != "synced" && *c.Lag > cfg.SyncTolerance.Seconds() {
		return fmt.Sprintf("lag %.0fs > %.0fs", *c.Lag, cfg.SyncTolerance.Seconds())
	}
	if !guard.IsZero() && c.LastUpdated.Add(freshnessSlack).Before(guard) {
		return "file newer than mirror db"
	}
	return ""
}

func countEligible(cfg *Config, mirrors []*Mirror, repo string) int {
	n := 0
	for _, m := range mirrors {
		if rejectReason(cfg, m, repo, time.Time{}) == "" {
			n++
		}
	}
	return n
}

func (s *State) selectMirrors(cfg *Config, repo, file string, client Place, known bool, now time.Time) Selection {
	if s.Fetched.IsZero() {
		return fallbackSelection(s.Fallback, nil)
	}
	pool := s.Mirrors
	if now.Sub(s.Fetched) > cfg.MaxStale.Duration {
		pool = slices.Clone(s.Mirrors)
		for _, f := range s.Fallback {
			if !slices.Contains(pool, f) {
				pool = append(pool, f)
			}
		}
	}
	guard := s.guardTime(repo, file)
	var healthy, rejected []Candidate
	for _, m := range pool {
		c := Candidate{Mirror: m, Distance: -1, Weight: m.Weight * cfg.tierWeight(m.Tier)}
		if known {
			c.Distance = cfg.GlobalDistanceKm
			if m.HasLoc {
				c.Distance = distanceKm(client.Lat, client.Lon, m.Lat, m.Lon)
			}
		}
		c.Reason = rejectReason(cfg, m, repo, guard)
		if c.Reason != "" {
			rejected = append(rejected, c)
			continue
		}
		healthy = append(healthy, c)
	}
	if len(healthy) == 0 {
		return fallbackSelection(s.Fallback, rejected)
	}
	slices.SortFunc(healthy, func(a, b Candidate) int {
		return cmp.Or(cmp.Compare(a.Distance, b.Distance), cmp.Compare(a.Mirror.Tier, b.Mirror.Tier), strings.Compare(a.Mirror.Base, b.Mirror.Base))
	})

	weighted := slices.ContainsFunc(healthy, func(c Candidate) bool { return c.Weight > 0 })
	leaders := healthy
	if weighted {
		leaders = slices.DeleteFunc(slices.Clone(healthy), func(c Candidate) bool { return c.Weight <= 0 })
	}
	isGlobal := func(c Candidate) bool { return c.Mirror.Country == "GLOBAL" }
	isTier1 := func(c Candidate) bool { return c.Mirror.Tier == 1 }
	var inGroup func(Candidate) bool
	switch {
	case known:
		d0 := leaders[0].Distance
		limit := max(d0*cfg.DistanceFactor, d0+cfg.DistanceSlackKm)
		inGroup = func(c Candidate) bool { return c.Distance <= limit }
	case slices.ContainsFunc(leaders, isGlobal):
		inGroup = isGlobal
	case slices.ContainsFunc(leaders, isTier1):
		inGroup = isTier1
	default:
		inGroup = func(Candidate) bool { return true }
	}

	var group, rest []Candidate
	for _, c := range healthy {
		switch {
		case weighted && c.Weight <= 0:
			c.Reason = "weight 0"
			rest = append(rest, c)
		case inGroup(c):
			group = append(group, c)
		default:
			c.Reason = "outside nearest group"
			rest = append(rest, c)
		}
	}
	return Selection{Ordered: append(weightedOrder(group), rest...), Rejected: rejected}
}

func weightedOrder(group []Candidate) []Candidate {
	total, positive := 0.0, 0
	for _, c := range group {
		if c.Weight > 0 {
			total += c.Weight
			positive++
		}
	}
	if total == 0 {
		if len(group) > 0 {
			group[0].Chance = 1
		}
		return group
	}
	for i := range group {
		group[i].Chance = max(group[i].Weight, 0) / total
	}
	out := make([]Candidate, 0, len(group))
	remaining := total
	for range positive {
		x := rand.Float64() * remaining
		pick := -1
		for i, c := range group {
			if c.Weight <= 0 {
				continue
			}
			pick = i
			x -= c.Weight
			if x < 0 {
				break
			}
		}
		out = append(out, group[pick])
		remaining -= group[pick].Weight
		group = slices.Delete(group, pick, pick+1)
	}
	return append(out, group...)
}

func fallbackSelection(fallback []*Mirror, rejected []Candidate) Selection {
	var cands []Candidate
	for _, m := range fallback {
		if !m.Disabled {
			cands = append(cands, Candidate{Mirror: m, Distance: -1, Weight: m.Weight})
		}
	}
	return Selection{Ordered: weightedOrder(cands), Rejected: rejected, Fallback: true}
}
