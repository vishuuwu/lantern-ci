package controller

import (
	"context"
	"log/slog"
	"math"
	"slices"

	"github.com/fastcode/lantern/internal/core"
)

// Jobs may burst past their profile's reserve, so each repo reserves
// clamp(p90 of its last peakWindow resident job peaks × peakHeadroom, reserve,
// ceiling). Resident peaks exclude page cache, which the kernel reclaims under
// pressure. The ceiling holds a learned reserve to learnedBudgetShare of the
// budget so one repo can never block every other; a larger profile reserve
// still applies.
const (
	peakWindow         = 10
	peakPercentile     = 0.9
	peakHeadroom       = 1.15
	learnedBudgetShare = 0.6
)

// percentile is the nearest-rank q-quantile of vals (0 when empty).
func percentile(vals []int64, q float64) int64 {
	if len(vals) == 0 {
		return 0
	}
	s := slices.Clone(vals)
	slices.Sort(s)
	rank := int(math.Ceil(q*float64(len(s)))) - 1
	return s[min(max(rank, 0), len(s)-1)]
}

func learnedReserve(peaks []int64, floor, ceiling int64) int64 {
	if len(peaks) == 0 {
		return floor
	}
	v := int64(float64(percentile(peaks, peakPercentile)) * peakHeadroom)
	if ceiling > 0 {
		v = min(v, ceiling)
	}
	return max(v, floor)
}

// reserveCeiling bounds a learned reserve by the job's limit and by
// learnedBudgetShare of the budget.
func (c *Controller) reserveCeiling(p core.Profile) int64 {
	ceiling := p.MemoryLimit
	if ceiling <= 0 {
		ceiling = c.set.MemoryMax
	}
	if b := int64(float64(c.set.MemoryBudget) * learnedBudgetShare); b > 0 && (ceiling <= 0 || b < ceiling) {
		ceiling = b
	}
	return ceiling
}

func (c *Controller) effectiveProfileLocked(rs *repoRuntime, p core.Profile) core.Profile {
	p.MemoryReserve = max(p.MemoryReserve, learnedReserve(rs.peaks, p.MemoryReserve, c.reserveCeiling(p)))
	if rs.status.MemoryReserve != p.MemoryReserve {
		rs.status.MemoryReserve = p.MemoryReserve
		c.markDirtyLocked(rs.name)
	}
	return p
}

func (rs *repoRuntime) addPeakLocked(peak int64) {
	if peak <= 0 {
		return
	}
	rs.peaks = append(rs.peaks, peak)
	if n := len(rs.peaks); n > peakWindow {
		rs.peaks = slices.Delete(rs.peaks, 0, n-peakWindow)
	}
}

func (c *Controller) seedPeaks(ctx context.Context) {
	records, err := c.deps.Store.ListRunners(ctx, false)
	if err != nil {
		c.log.Warn("listing runner records; memory reservations start from the profiles", slog.Any("err", err))
		return
	}
	finished := slices.DeleteFunc(records, func(r core.RunnerRecord) bool {
		return r.FinishedAt == nil || r.MemoryPeakResident <= 0 || r.JobName == ""
	})
	slices.SortStableFunc(finished, func(a, b core.RunnerRecord) int { return a.FinishedAt.Compare(*b.FinishedAt) })
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range finished {
		if rs := c.repos[r.RepoName]; rs != nil {
			rs.addPeakLocked(r.MemoryPeakResident)
		}
	}
	for _, rs := range c.repos {
		if p, err := c.profileFor(rs.repo); err == nil {
			c.effectiveProfileLocked(rs, p)
		}
	}
}
