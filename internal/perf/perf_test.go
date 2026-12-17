package perf

import (
	"math"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

var (
	spark = Key{"spark", "m", "vllm"}
	mini  = Key{"mini", "m", "llama"}
)

func book() *Book {
	m := &config.Model{Name: "m", Deployments: []*config.Deployment{
		{Name: "vllm", Slots: 8, Expect: config.Expect{PrefillTPS: 1000, DecodeTPS: 200}},
		{Name: "llama", Slots: 2, Expect: config.Expect{PrefillTPS: 500, DecodeTPS: 50}}}}
	return NewBook([]*config.Model{m}, map[string]config.Hardware{"spark": {Weight: 2}})
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6*max(1, math.Abs(b)) }

func TestDecodeCurve(t *testing.T) {
	p := Profile{Slots: 8, Decode: map[int]float64{2: 40, 8: 25}}
	for n, want := range map[int]float64{1: 40, 2: 40, 5: 32.5, 8: 25, 16: 12.5} {
		if got := p.DecodeAt(n); !near(got, want) {
			t.Errorf("DecodeAt(%d) = %v, want %v", n, got, want)
		}
	}
	if c := p.Capacity(); !near(c, 200) {
		t.Errorf("capacity %v", c)
	}
}

// A request has one price, set by the reference hardware, and slower machines
// deliver proportionally less work per second.
func TestCostDoesNotDependOnTheMachine(t *testing.T) {
	b := book()
	t0 := time.Unix(1e9, 0)
	b.SetBenchmark(spark, 8, 1000, map[int]float64{8: 25}, t0)
	before := b.Cost("m", 1000, 200)
	if !near(before, 2*(1+1)) {
		t.Errorf("cost %v", before)
	}
	b.SetBenchmark(mini, 2, 250, map[int]float64{2: 25}, t0.Add(time.Hour))
	if after := b.Cost("m", 1000, 200); !near(after, before) {
		t.Errorf("a slower machine joining changed the price from %v to %v", before, after)
	}
	b.SetBenchmark(spark, 8, 1000, map[int]float64{8: 25}, t0.Add(30*24*time.Hour))
	if after := b.Cost("m", 1000, 200); !near(after, before) {
		t.Errorf("benchmarking the reference again changed the price from %v to %v", before, after)
	}
	if s, m := b.Speed(spark), b.Speed(mini); !near(s, 2) || !near(m, 0.5) {
		t.Errorf("speeds: spark %v, mini %v", s, m)
	}
}

func TestOutliersPullGently(t *testing.T) {
	b := book()
	b.SetBenchmark(spark, 8, 1000, map[int]float64{8: 25}, time.Now())
	if r := b.ObserveDecode(spark, 8, 0.25); !near(r, 0.01) {
		t.Errorf("ratio %v", r)
	}
	if p, _ := b.Measured(spark); p.Decode[8] < 24 {
		t.Errorf("one sick reading moved the profile to %v", p.Decode[8])
	}
	for range 500 {
		b.ObserveDecode(spark, 8, 20)
	}
	if p, _ := b.Measured(spark); math.Abs(p.Decode[8]-20) > 0.1 {
		t.Errorf("steady readings of 20 left the profile at %v", p.Decode[8])
	}
	if len(b.TakeDirty()) != 1 || len(b.TakeDirty()) != 0 {
		t.Error("dirty tracking")
	}
}

func TestObservingWithoutABenchmark(t *testing.T) {
	b := book()
	if r := b.ObserveDecode(mini, 2, 12.5); !near(r, 0.5) {
		t.Errorf("ratio to the configured guess: %v", r)
	}
	if _, ok := b.Measured(mini); ok {
		t.Error("live traffic made up a profile")
	}
}
