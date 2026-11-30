package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// One point on the merged timeline. Counters only grow, except when ProxySQL restarts;
// gauges are the value at that moment (or an hourly average for rollup rows).
type point struct {
	t        float64 // unix seconds
	counters [nCounters]float64
	gauges   [nGauges]float64
}

const (
	cQuestions = iota
	cSlow
	cConnFail
	cAborted
	nCounters
)

const (
	gClient = iota
	gServer
	nGauges
)

// timeline merges history and live points, oldest first, with restarts removed from the counters.
type timeline struct {
	pts []point
}

// newTimeline takes points from coarse to fine sources. A later source only adds points newer
// than everything before it, so live seconds extend the saved minutes instead of overlapping them.
func newTimeline(sources ...[]point) timeline {
	var pts []point
	for _, src := range sources {
		sorted := append([]point(nil), src...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].t < sorted[j].t })
		for _, p := range sorted {
			if len(pts) == 0 || p.t > pts[len(pts)-1].t {
				pts = append(pts, p)
			}
		}
	}
	// A counter that goes down means ProxySQL restarted and counted again from zero.
	var offset, prev [nCounters]float64
	for i := range pts {
		for c := 0; c < nCounters; c++ {
			raw := pts[i].counters[c]
			if i > 0 && raw < prev[c] {
				offset[c] += prev[c]
			}
			prev[c] = raw
			pts[i].counters[c] = raw + offset[c]
		}
	}
	return timeline{pts: pts}
}

func (tl timeline) empty() bool { return len(tl.pts) == 0 }

// counterAt interpolates a counter at time t, clamped to the data's time range.
func (tl timeline) counterAt(c int, t float64) float64 {
	pts := tl.pts
	if t <= pts[0].t {
		return pts[0].counters[c]
	}
	last := pts[len(pts)-1]
	if t >= last.t {
		return last.counters[c]
	}
	i := sort.Search(len(pts), func(i int) bool { return pts[i].t >= t })
	a, b := pts[i-1], pts[i]
	f := (t - a.t) / (b.t - a.t)
	return a.counters[c] + f*(b.counters[c]-a.counters[c])
}

// rates gives the per-second rate of a counter for each of n equal columns in [from, to].
// Columns with no data are NaN.
func (tl timeline) rates(c int, from, to float64, n int) []float64 {
	out := make([]float64, n)
	step := (to - from) / float64(n)
	for i := range out {
		out[i] = math.NaN()
		if tl.empty() {
			continue
		}
		a, b := from+float64(i)*step, from+float64(i+1)*step
		first, last := tl.pts[0].t, tl.pts[len(tl.pts)-1].t
		a, b = math.Max(a, first), math.Min(b, last)
		if b <= a {
			continue
		}
		out[i] = (tl.counterAt(c, b) - tl.counterAt(c, a)) / (b - a)
	}
	return out
}

// gauges gives the last known value of a gauge at the end of each column.
func (tl timeline) gaugeCols(g int, from, to float64, n int) []float64 {
	out := make([]float64, n)
	step := (to - from) / float64(n)
	j := -1
	for i := range out {
		end := from + float64(i+1)*step
		for j+1 < len(tl.pts) && tl.pts[j+1].t <= end {
			j++
		}
		if j < 0 || end-tl.pts[j].t > 2*3600 {
			out[i] = math.NaN()
			continue
		}
		out[i] = tl.pts[j].gauges[g]
	}
	return out
}

// delta is how much a counter grew inside [from, to].
func (tl timeline) delta(c int, from, to float64) float64 {
	if tl.empty() {
		return 0
	}
	return tl.counterAt(c, to) - tl.counterAt(c, math.Max(from, tl.pts[0].t))
}

// barChart draws values as rows of block characters, top row first.
func barChart(vals []float64, max float64, height int) []string {
	blocks := []rune(" ▁▂▃▄▅▆▇█")
	rows := make([]string, height)
	for r := 0; r < height; r++ {
		var b strings.Builder
		level := height - 1 - r
		for _, v := range vals {
			if math.IsNaN(v) {
				if r == height-1 {
					b.WriteRune('·')
				} else {
					b.WriteRune(' ')
				}
				continue
			}
			eighths := int(math.Round(v / max * float64(height*8)))
			if v > 0 && eighths == 0 {
				eighths = 1 // keep any activity visible
			}
			cell := eighths - level*8
			switch {
			case cell <= 0:
				b.WriteRune(' ')
			case cell >= 8:
				b.WriteRune(blocks[8])
			default:
				b.WriteRune(blocks[cell])
			}
		}
		rows[r] = b.String()
	}
	return rows
}

// niceMax rounds up to 1, 2 or 5 times a power of ten, so the scale reads well.
func niceMax(v, floor float64) float64 {
	if math.IsNaN(v) || v < floor {
		v = floor
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 5, 10} {
		if v <= m*p {
			return m * p
		}
	}
	return 10 * p
}

func stats(vals []float64) (last, peak float64) {
	last, peak = math.NaN(), 0
	for _, v := range vals {
		if math.IsNaN(v) {
			continue
		}
		last = v
		if v > peak {
			peak = v
		}
	}
	return last, peak
}

func fmtNum(v float64) string {
	switch {
	case math.IsNaN(v):
		return "–"
	case v >= 1e6:
		return fmt.Sprintf("%.1fM", v/1e6)
	case v >= 10000:
		return fmt.Sprintf("%.1fk", v/1e3)
	case v >= 100 || v == math.Trunc(v):
		return fmt.Sprintf("%.0f", v)
	case v >= 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

// fmtMs formats microseconds as milliseconds.
func fmtMs(us float64) string {
	ms := us / 1000
	switch {
	case ms >= 100:
		return fmt.Sprintf("%.0f", ms)
	case ms >= 10:
		return fmt.Sprintf("%.1f", ms)
	default:
		return fmt.Sprintf("%.2f", ms)
	}
}

func fmtInt(v float64) string {
	s := fmt.Sprintf("%.0f", v)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}
