// Package perf keeps what is known about the speed of each combination of
// hardware, model and deployment, and prices requests with it.
package perf

import (
	"math"
	"sort"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// Key identifies a profile. The deployment is part of it because the same
// model runs at different speeds under different engines.
type Key struct {
	Hardware   string `json:"hardware"`
	Model      string `json:"model"`
	Deployment string `json:"deployment"`
}

// Profile is the measured speed of one Key.
type Profile struct {
	Key
	// PrefillTPS is prompt tokens per second, none of them cached.
	PrefillTPS float64 `json:"prefill_tps"`
	// Decode maps a number of concurrent requests to the tokens per second
	// each of them gets.
	Decode map[int]float64 `json:"decode_tps_per_request"`
	// StartupSeconds is job start to engine ready, download included. Until
	// StartupMeasured, it is the deployment's expected startup.
	StartupSeconds  float64   `json:"startup_seconds"`
	StartupMeasured bool      `json:"startup_measured"`
	Slots           int       `json:"slots"`
	BenchmarkedAt   time.Time `json:"benchmarked_at"`
	// FirstAt is the first benchmark. The earliest one is the price reference.
	FirstAt time.Time `json:"first_benchmarked_at"`
	Samples int64     `json:"samples"`
}

// Capacity is the most tokens per second all requests together can get.
func (p Profile) Capacity() float64 {
	best := 0.0
	for n, r := range p.Decode {
		if n <= p.Slots || p.Slots == 0 {
			best = max(best, float64(n)*r)
		}
	}
	return best
}

// DecodeAt is the tokens per second one of n concurrent requests gets,
// interpolated between the measured points.
func (p Profile) DecodeAt(n int) float64 {
	if r, ok := p.Decode[n]; ok {
		return r
	}
	lo, hi := 0, 0
	for k := range p.Decode {
		if k < n && k > lo {
			lo = k
		}
		if k > n && (hi == 0 || k < hi) {
			hi = k
		}
	}
	switch {
	case lo == 0 && hi == 0:
		return 0
	case lo == 0:
		return p.Decode[hi]
	case hi == 0:
		// Past the last measurement the total no longer grows.
		return p.Decode[lo] * float64(lo) / float64(n)
	}
	f := float64(n-lo) / float64(hi-lo)
	return p.Decode[lo] + f*(p.Decode[hi]-p.Decode[lo])
}

// gpuSeconds is the GPU time a request costs on this hardware when the engine
// is full.
func (p Profile) gpuSeconds(prompt, output float64) float64 {
	s := 0.0
	if p.PrefillTPS > 0 {
		s += prompt / p.PrefillTPS
	}
	if c := p.Capacity(); c > 0 {
		s += output / c
	}
	return s
}

func (p Profile) clone() Profile {
	d := make(map[int]float64, len(p.Decode))
	for k, v := range p.Decode {
		d[k] = v
	}
	p.Decode = d
	return p
}

// traffic is what a model's requests look like.
type traffic struct {
	prompt        float64 // uncached tokens
	output        map[string]float64
	bytesPerToken float64
}

// Book holds every profile. It is safe for concurrent use.
type Book struct {
	mu       sync.Mutex
	profiles map[Key]*Profile
	dirty    map[Key]bool
	traffic  map[string]*traffic
	models   map[string]*config.Model
	hardware map[string]config.Hardware
}

const (
	liveAlpha    = 0.05 // weight of one live observation
	trafficAlpha = 0.05
	startupAlpha = 0.3
	// outlier bounds how far one observation may be from the profile and
	// still pull on it in proportion, so that a sick machine does not redefine
	// what its whole class is expected to do.
	outlier = 2.0
)

// NewBook returns a book for these models.
func NewBook(models []*config.Model, hardware map[string]config.Hardware) *Book {
	b := &Book{
		profiles: map[Key]*Profile{},
		dirty:    map[Key]bool{},
		traffic:  map[string]*traffic{},
		models:   map[string]*config.Model{},
		hardware: hardware,
	}
	for _, m := range models {
		b.models[m.Name] = m
		b.traffic[m.Name] = &traffic{prompt: 1000, output: map[string]float64{}, bytesPerToken: 4}
	}
	return b
}

// Load adds saved profiles.
func (b *Book) Load(ps []Profile) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range ps {
		c := p.clone()
		if !c.StartupMeasured {
			c.StartupSeconds = b.expected(c.Key).StartupSeconds
		}
		b.profiles[p.Key] = &c
	}
}

// TakeDirty returns the profiles changed since the last call.
func (b *Book) TakeDirty() []Profile {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Profile, 0, len(b.dirty))
	for k := range b.dirty {
		out = append(out, b.profiles[k].clone())
	}
	clear(b.dirty)
	return out
}

// All returns every measured profile, in a stable order.
func (b *Book) All() []Profile {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Profile, 0, len(b.profiles))
	for _, p := range b.profiles {
		out = append(out, p.clone())
	}
	sort.Slice(out, func(i, j int) bool {
		a, c := out[i].Key, out[j].Key
		if a.Model != c.Model {
			return a.Model < c.Model
		}
		if a.Hardware != c.Hardware {
			return a.Hardware < c.Hardware
		}
		return a.Deployment < c.Deployment
	})
	return out
}

// Measured returns the profile for k if there is one.
func (b *Book) Measured(k Key) (Profile, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.profiles[k]; p != nil {
		return p.clone(), true
	}
	return Profile{}, false
}

// Get returns the profile for k, or the configured guess.
func (b *Book) Get(k Key) Profile {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.get(k).clone()
}

func (b *Book) get(k Key) *Profile {
	if p := b.profiles[k]; p != nil {
		return p
	}
	return b.expected(k)
}

func (b *Book) expected(k Key) *Profile {
	p := &Profile{Key: k, PrefillTPS: 500, Decode: map[int]float64{1: 50}, Slots: 1, StartupSeconds: 600}
	m := b.models[k.Model]
	if m == nil {
		return p
	}
	if d := m.Deployment(k.Deployment); d != nil {
		p.PrefillTPS = d.Expect.PrefillTPS
		p.Slots = d.Slots
		p.Decode = map[int]float64{d.Slots: d.Expect.DecodeTPS / float64(d.Slots)}
		p.StartupSeconds = d.Expect.Startup.D().Seconds()
	}
	return p
}

// ForDeployment returns the best guess for a worker whose hardware is not known
// yet: the most used profile of the deployment, or the configured guess.
func (b *Book) ForDeployment(model, deployment string) Profile {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.forDeployment(model, deployment).clone()
}

func (b *Book) forDeployment(model, deployment string) *Profile {
	var best *Profile
	for k, p := range b.profiles {
		if k.Model != model || k.Deployment != deployment {
			continue
		}
		if best == nil || p.Samples > best.Samples || (p.Samples == best.Samples && k.Hardware < best.Hardware) {
			best = p
		}
	}
	if best == nil {
		best = b.expected(Key{Model: model, Deployment: deployment})
	}
	return best
}

// SetBenchmark replaces a profile's speeds with fresh measurements.
func (b *Book) SetBenchmark(k Key, slots int, prefill float64, decode map[int]float64, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.profiles[k]
	if p == nil {
		p = &Profile{Key: k, StartupSeconds: b.expected(k).StartupSeconds}
		b.profiles[k] = p
	}
	p.PrefillTPS = prefill
	p.Slots = slots
	p.BenchmarkedAt = now
	if p.FirstAt.IsZero() {
		p.FirstAt = now
	}
	p.Decode = map[int]float64{}
	for n, r := range decode {
		p.Decode[n] = r
	}
	b.dirty[k] = true
}

// blend moves old towards v, treating v as no further away than outlier.
func blend(old, v, alpha float64) float64 {
	if old <= 0 {
		return v
	}
	v = min(max(v, old/outlier), old*outlier)
	return old + alpha*(v-old)
}

// ObserveDecode records that one of n concurrent requests got tps, and returns
// how that compares with the profile: 1 is as expected, 0.5 half as fast.
func (b *Book) ObserveDecode(k Key, n int, tps float64) float64 {
	if tps <= 0 || n < 1 {
		return 1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	want := b.get(k).DecodeAt(n)
	if want <= 0 {
		return 1
	}
	if p := b.profiles[k]; p != nil {
		p.Decode[n] = blend(want, tps, liveAlpha)
		p.Samples++
		b.dirty[k] = true
	}
	return tps / want
}

// ObservePrefill is ObserveDecode for prompt processing.
func (b *Book) ObservePrefill(k Key, tps float64) float64 {
	if tps <= 0 {
		return 1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	want := b.get(k).PrefillTPS
	if want <= 0 {
		return 1
	}
	if p := b.profiles[k]; p != nil {
		p.PrefillTPS = blend(want, tps, liveAlpha)
		p.Samples++
		b.dirty[k] = true
	}
	return tps / want
}

// ObserveStartup records how long a worker took from job start to ready.
func (b *Book) ObserveStartup(k Key, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.profiles[k]; p != nil {
		if !p.StartupMeasured {
			p.StartupSeconds, p.StartupMeasured = d.Seconds(), true
		} else {
			p.StartupSeconds += startupAlpha * (d.Seconds() - p.StartupSeconds)
		}
		b.dirty[k] = true
	}
}

// reference is the profile that prices a model, and what its GPU is worth. It
// is the configured hardware or else the one benchmarked first, so that prices
// do not move when a different machine joins.
func (b *Book) reference(model string) (*Profile, float64) {
	m := b.models[model]
	var best *Profile
	for k, p := range b.profiles {
		if k.Model != model {
			continue
		}
		if m != nil && m.ReferenceHardware != "" && k.Hardware != m.ReferenceHardware {
			continue
		}
		if best == nil || p.FirstAt.Before(best.FirstAt) ||
			(p.FirstAt.Equal(best.FirstAt) && k.Hardware+k.Deployment < best.Hardware+best.Deployment) {
			best = p
		}
	}
	if best == nil {
		k := Key{Model: model}
		if m != nil {
			k.Hardware = m.ReferenceHardware
			if len(m.Deployments) > 0 {
				k.Deployment = m.Deployments[0].Name
			}
		}
		best = b.expected(k)
	}
	w := 1.0
	if h, ok := b.hardware[best.Hardware]; ok {
		w = h.Weight
	}
	return best, w
}

// Cost is the price of a request in normalized GPU-seconds: its time on the
// model's reference hardware. It is the same wherever the request runs.
func (b *Book) Cost(model string, uncachedPrompt, output int) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, w := b.reference(model)
	return w * p.gpuSeconds(float64(uncachedPrompt), float64(output))
}

// Speed is how many normalized GPU-seconds of work a worker does per second,
// for this model's usual mix of prompt and output.
func (b *Book) Speed(k Key) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.speed(k.Model, b.get(k))
}

// DeploymentSpeed is Speed for a worker whose hardware is not known yet.
func (b *Book) DeploymentSpeed(model, deployment string) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.speed(model, b.forDeployment(model, deployment))
}

func (b *Book) speed(model string, p *Profile) float64 {
	prompt, out := 1000.0, defaultOutput
	if t := b.traffic[model]; t != nil {
		prompt = t.prompt
		if len(t.output) > 0 {
			out = 0
			for _, v := range t.output {
				out += v / float64(len(t.output))
			}
		}
	}
	prompt, out = max(prompt, 1), max(out, 1)
	ref, w := b.reference(model)
	own := p.gpuSeconds(prompt, out)
	if own <= 0 {
		return 0
	}
	return w * ref.gpuSeconds(prompt, out) / own
}

const defaultOutput = 256.0

// ExpectedOutput is the usual number of output tokens of a class of requests,
// at most limit when that is positive.
func (b *Book) ExpectedOutput(model, class string, limit int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := defaultOutput
	if t := b.traffic[model]; t != nil {
		if o, ok := t.output[class]; ok {
			v = o
		}
	}
	if limit > 0 {
		v = min(v, float64(limit))
	}
	return int(math.Ceil(v))
}

// EstimateTokens converts prompt bytes to tokens.
func (b *Book) EstimateTokens(model string, bytes int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	per := 4.0
	if t := b.traffic[model]; t != nil {
		per = t.bytesPerToken
	}
	return int(math.Ceil(float64(bytes) / per))
}

// ObserveRequest records the shape of a finished request.
func (b *Book) ObserveRequest(model, class string, promptBytes, prompt, cached, output int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.traffic[model]
	if t == nil {
		return
	}
	if prompt >= 50 && promptBytes > 0 {
		r := min(max(float64(promptBytes)/float64(prompt), 1), 16)
		t.bytesPerToken += trafficAlpha * (r - t.bytesPerToken)
	}
	t.prompt += trafficAlpha * (float64(max(prompt-cached, 0)) - t.prompt)
	if old, ok := t.output[class]; ok {
		t.output[class] = old + trafficAlpha*(float64(output)-old)
	} else {
		t.output[class] = defaultOutput + trafficAlpha*(float64(output)-defaultOutput)
	}
}
