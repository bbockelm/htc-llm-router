package stats

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// hist is a cumulative histogram: counts[i] observations at or below
// bounds[i], n in all.
type hist struct {
	bounds, counts []float64
	n              float64
}

// add merges a Prometheus histogram with the same buckets.
func (h *hist) add(p *dto.Histogram) {
	if h.bounds == nil {
		for _, b := range p.GetBucket() {
			h.bounds = append(h.bounds, b.GetUpperBound())
		}
		h.counts = make([]float64, len(h.bounds))
	}
	for i, b := range p.GetBucket() {
		if i < len(h.counts) {
			h.counts[i] += float64(b.GetCumulativeCount())
		}
	}
	h.n += float64(p.GetSampleCount())
}

// minus is what was observed after base.
func (h hist) minus(base hist) hist {
	out := hist{bounds: h.bounds, counts: make([]float64, len(h.counts)), n: h.n - base.n}
	for i := range h.counts {
		out.counts[i] = h.counts[i]
		if i < len(base.counts) {
			out.counts[i] -= base.counts[i]
		}
	}
	return out
}

// quantile interpolates within buckets, as Prometheus's histogram_quantile
// does. Past the last bucket it returns the last bound.
func (h hist) quantile(q float64) (float64, bool) {
	if h.n <= 0 || len(h.bounds) == 0 {
		return 0, false
	}
	rank := q * h.n
	lo, below := 0.0, 0.0
	for i, c := range h.counts {
		if c >= rank && c > below {
			return lo + (h.bounds[i]-lo)*(rank-below)/(c-below), true
		}
		lo, below = h.bounds[i], c
	}
	return h.bounds[len(h.bounds)-1], true
}

// modelSample is one model at one moment. Counters and histograms count from
// the router's start.
type modelSample struct {
	requests, failed, output   float64
	ttft, wait, startup, speed hist

	queued, running  int
	capacity, demand float64
}

type sample struct {
	at     time.Time
	models map[string]*modelSample
}

// collect reads a metric vector's current values.
func collect(c prometheus.Collector) []*dto.Metric {
	ch := make(chan prometheus.Metric)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	var out []*dto.Metric
	for m := range ch {
		var d dto.Metric
		if m.Write(&d) == nil {
			out = append(out, &d)
		}
	}
	return out
}

func label(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

// take reads the metrics and the scheduler.
func (s *Server) take(now time.Time) sample {
	out := sample{at: now, models: map[string]*modelSample{}}
	for _, m := range s.Config.Models {
		out.models[m.Name] = &modelSample{}
	}
	get := func(m *dto.Metric) *modelSample { return out.models[label(m, "model")] }
	for _, m := range collect(s.Metrics.Requests) {
		if ms := get(m); ms != nil {
			v := m.GetCounter().GetValue()
			ms.requests += v
			if code, _ := strconv.Atoi(label(m, "code")); code >= 500 {
				ms.failed += v
			}
		}
	}
	for _, m := range collect(s.Metrics.Tokens) {
		if ms := get(m); ms != nil && label(m, "kind") == "output" {
			ms.output += m.GetCounter().GetValue()
		}
	}
	for _, h := range []struct {
		c   prometheus.Collector
		get func(*modelSample) *hist
	}{
		{s.Metrics.TTFT, func(ms *modelSample) *hist { return &ms.ttft }},
		{s.Metrics.QueueWait, func(ms *modelSample) *hist { return &ms.wait }},
		{s.Metrics.Startup, func(ms *modelSample) *hist { return &ms.startup }},
		{s.Metrics.OutputSpeed, func(ms *modelSample) *hist { return &ms.speed }},
	} {
		for _, m := range collect(h.c) {
			if ms := get(m); ms != nil {
				h.get(ms).add(m.GetHistogram())
			}
		}
	}
	for name, ms := range out.models {
		st := s.Sched.Stats(name)
		for _, c := range sched.Classes {
			ms.queued += st.Queued[c]
			ms.demand += st.Rate[c]
		}
		for _, w := range st.Workers {
			ms.running += w.Inflight
			if w.State == sched.Ready.String() {
				ms.capacity += w.Speed
			}
		}
	}
	return out
}

// ring keeps samples at least every apart, for keep.
type ring struct {
	every, keep time.Duration
	samples     []sample
}

func (r *ring) add(x sample) {
	if n := len(r.samples); n > 0 && x.at.Sub(r.samples[n-1].at) < r.every {
		return
	}
	drop := 0
	for drop < len(r.samples) && x.at.Sub(r.samples[drop].at) > r.keep {
		drop++
	}
	r.samples = append(r.samples[drop:], x)
}

// at returns the latest sample at or before t.
func (r *ring) at(t time.Time) (sample, bool) {
	for i := len(r.samples) - 1; i >= 0; i-- {
		if !r.samples[i].at.After(t) {
			return r.samples[i], true
		}
	}
	return sample{}, false
}
