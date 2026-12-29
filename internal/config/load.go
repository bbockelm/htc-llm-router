package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	hconfig "github.com/htcondor/golang-htcondor/config"
)

// Subsystem is the HTCondor subsystem the router reads its configuration as.
const Subsystem = "LLM_ROUTER"

// Knob prefixes.
const (
	routerPrefix     = "LLM_ROUTER_"
	modelPrefix      = "LLM_MODEL_"
	deploymentPrefix = "LLM_DEPLOYMENT_"
)

// knobTagRE is for the model and deployment tags in knob names.
var knobTagRE = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// Options says where the configuration is.
type Options struct {
	// File is the root configuration file. Empty means CONDOR_CONFIG or the
	// usual locations, as for any HTCondor program.
	File string
	// LocalName lets two routers share one configuration: LLM_ROUTER.<name>.X
	// and <name>.X override X.
	LocalName string
}

// Load reads, defaults and validates the configuration.
func Load(o Options) (*Config, error) {
	if o.File != "" {
		// CONFIG_ROOT is the file's directory, and must not depend on where
		// the router was started.
		abs, err := filepath.Abs(o.File)
		if err != nil {
			return nil, err
		}
		o.File = abs
	}
	h, err := hconfig.NewWithOptions(hconfig.ConfigOptions{Subsystem: Subsystem, LocalName: o.LocalName, ConfigFile: o.File})
	if err != nil {
		return nil, fmt.Errorf("HTCondor configuration: %w", err)
	}
	c, err := FromHTCondor(h)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// FromHTCondor reads the router's knobs from a configuration already loaded.
func FromHTCondor(h *hconfig.Config) (*Config, error) {
	s := &source{h: h, used: map[string]bool{}}
	c := &Config{htc: h}
	s.fill(reflect.ValueOf(c).Elem(), []string{routerPrefix})
	if c.StateDir == "" {
		if dir, ok := h.Get("LOCAL_DIR"); ok && dir != "" {
			c.StateDir = dir + "/lib/htc-llm-router"
		}
	}
	for i, b := range c.Workers.CCB.Brokers {
		if !strings.Contains(b, ":") && !strings.HasPrefix(b, "<") {
			c.Workers.CCB.Brokers[i] = b + ":9618"
		}
	}

	tags, _, _ := s.get(routerPrefix + "MODELS")
	seen := map[string]bool{}
	for _, tag := range hconfig.SplitConfigList(tags) {
		if !knobTagRE.MatchString(tag) {
			s.errs = append(s.errs, fmt.Errorf("LLM_ROUTER_MODELS: model tag %q: use letters and digits", tag))
			continue
		}
		if seen[strings.ToUpper(tag)] {
			s.errs = append(s.errs, fmt.Errorf("LLM_ROUTER_MODELS lists %s twice", tag))
			continue
		}
		seen[strings.ToUpper(tag)] = true
		m := &Model{Tag: tag, Name: tag}
		mp := modelPrefix + tag + "_"
		s.fill(reflect.ValueOf(m).Elem(), []string{mp})
		deps, _, _ := s.get(mp + "DEPLOYMENTS")
		for _, d := range hconfig.SplitConfigList(deps) {
			dep := &Deployment{Name: d}
			if !knobTagRE.MatchString(d) {
				s.errs = append(s.errs, fmt.Errorf("%sDEPLOYMENTS: deployment tag %q: use letters and digits", mp, d))
				continue
			}
			// A deployment's own knob, or one shared by every model that
			// lists a deployment of this tag.
			prefixes := []string{deploymentPrefix + tag + "_" + d + "_", deploymentPrefix + d + "_"}
			s.fill(reflect.ValueOf(dep).Elem(), prefixes)
			s.nonEmpty(prefixes, "ALLOWED_USERS", "ALLOWED_GATEWAYS")
			m.Deployments = append(m.Deployments, dep)
		}
		c.Models = append(c.Models, m)
	}
	if err := errors.Join(s.errs...); err != nil {
		return nil, err
	}
	c.Warnings = s.unused()
	c.setDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	c.Warnings = append(c.Warnings, c.warnings()...)
	return c, nil
}

// nonEmpty refuses a list knob that is set but names nothing, as when it
// refers to a macro that is not defined: an allowlist that is empty would let
// everyone in. Of the prefixes, the first that sets the knob is the one used.
func (s *source) nonEmpty(prefixes []string, knobs ...string) {
	for _, k := range knobs {
		for _, p := range prefixes {
			v, found, err := s.h.GetChecked(p + k)
			if err != nil || !found {
				continue
			}
			if len(hconfig.SplitConfigList(v)) == 0 {
				s.errs = append(s.errs, fmt.Errorf("%s%s is set but names no one; remove it to open the deployment to everyone", p, k))
			}
			break
		}
	}
}

// HTC returns the HTCondor configuration the router's came from. Its
// client settings reach the schedd and the brokers.
func (c *Config) HTC() *hconfig.Config { return c.htc }

type source struct {
	h    *hconfig.Config
	used map[string]bool
	errs []error
}

// get returns the first of the knobs that is set, and which one it was. An
// empty value counts as unset, as it does for HTCondor's own knobs.
func (s *source) get(names ...string) (value, name string, ok bool) {
	for _, n := range names {
		s.used[strings.ToUpper(n)] = true
		v, found, err := s.h.GetChecked(n)
		if err != nil {
			s.errs = append(s.errs, fmt.Errorf("%s: %w", n, err))
			return "", n, false
		}
		if v = strings.TrimSpace(v); found && v != "" {
			return v, n, true
		}
	}
	return "", "", false
}

// fill sets every field tagged knob from the first prefix that has it. A tag
// ending in * names a struct whose knobs carry that extra prefix; one starting
// with = is a knob of HTCondor's own, read without a prefix.
func (s *source) fill(v reflect.Value, prefixes []string) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("knob")
		if tag == "" || !f.IsExported() {
			continue
		}
		if sub, ok := strings.CutSuffix(tag, "*"); ok {
			ps := make([]string, len(prefixes))
			for j, p := range prefixes {
				ps[j] = p + sub
			}
			s.fill(v.Field(i), ps)
			continue
		}
		var names []string
		if n, ok := strings.CutPrefix(tag, "="); ok {
			names = []string{n}
		} else {
			for _, p := range prefixes {
				names = append(names, p+tag)
			}
		}
		raw, name, ok := s.get(names...)
		if !ok {
			continue
		}
		if err := set(v.Field(i), raw); err != nil {
			s.errs = append(s.errs, fmt.Errorf("%s = %s: %w", name, raw, err))
		}
	}
}

// knobValue is a type that reads its own value.
type knobValue interface{ setKnob(string) error }

func set(v reflect.Value, raw string) error {
	if kv, ok := v.Addr().Interface().(knobValue); ok {
		return kv.setKnob(raw)
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(raw)
	case reflect.Slice:
		v.Set(reflect.ValueOf(hconfig.SplitConfigList(raw)))
	case reflect.Int, reflect.Int64:
		n, err := evalNumber(raw)
		if err != nil {
			return err
		}
		if n != float64(int64(n)) {
			return errors.New("not a whole number")
		}
		v.SetInt(int64(n))
	case reflect.Float64:
		n, err := evalNumber(raw)
		if err != nil {
			return err
		}
		v.SetFloat(n)
	case reflect.Bool:
		b, ok := hconfig.StringIsBooleanParam(raw)
		if !ok {
			return errors.New("not true or false")
		}
		v.SetBool(b)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		if err := set(p.Elem(), raw); err != nil {
			return err
		}
		v.Set(p)
	default:
		return fmt.Errorf("cannot read a %s", v.Type())
	}
	return nil
}

// evalNumber evaluates a number the way HTCondor's integer knobs do: as a
// ClassAd expression, so that 15 * $(MINUTE) works.
func evalNumber(raw string) (float64, error) {
	e, err := classad.ParseExpr(raw)
	if err != nil {
		return 0, err
	}
	n, err := e.Eval(nil).NumberValue()
	if err != nil {
		return 0, errors.New("not a number")
	}
	return n, nil
}

func (d *Duration) setKnob(raw string) error {
	v, err := time.ParseDuration(raw)
	if err != nil {
		n, nerr := evalNumber(raw)
		if nerr != nil {
			return errors.New("want seconds, an expression such as 15 * $(MINUTE), or a duration such as 90s")
		}
		v = time.Duration(n * float64(time.Second))
	}
	if v < 0 {
		return errors.New("negative")
	}
	*d = Duration(v)
	return nil
}

// Args are words split as the submit command arguments are: whitespace
// separates them, single quotes group them, and two single quotes inside a
// group are one. A value in double quotes, as a submit file has it, is taken
// from inside them.
type Args []string

func (a *Args) setKnob(raw string) error {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = raw[1 : len(raw)-1]
	}
	var (
		out    []string
		word   strings.Builder
		inWord bool
	)
	for i := 0; i < len(raw); i++ {
		switch ch := raw[i]; ch {
		case '\'':
			inWord = true
			closed := false
			for i++; i < len(raw); i++ {
				if raw[i] != '\'' {
					word.WriteByte(raw[i])
					continue
				}
				if i+1 < len(raw) && raw[i+1] == '\'' {
					word.WriteByte('\'')
					i++
					continue
				}
				closed = true
				break
			}
			if !closed {
				return errors.New("unbalanced single quote")
			}
		case ' ', '\t', '\n', '\r':
			if inWord {
				out = append(out, word.String())
				word.Reset()
				inWord = false
			}
		default:
			inWord = true
			word.WriteByte(ch)
		}
	}
	if inWord {
		out = append(out, word.String())
	}
	*a = out
	return nil
}

// Pairs are NAME=value words, split like Args.
type Pairs map[string]string

func (p *Pairs) setKnob(raw string) error {
	var words Args
	if err := words.setKnob(raw); err != nil {
		return err
	}
	out := Pairs{}
	for _, w := range words {
		k, v, ok := strings.Cut(w, "=")
		if !ok || k == "" {
			return fmt.Errorf("%q is not NAME=value", w)
		}
		out[k] = v
	}
	*p = out
	return nil
}

// Weights are "name = number" pairs separated by commas. Names may have spaces.
type Weights map[string]float64

func (w *Weights) setKnob(raw string) error {
	out := Weights{}
	for item := range strings.SplitSeq(raw, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		i := strings.LastIndex(item, "=")
		if i <= 0 {
			return fmt.Errorf("%q is not name = weight", item)
		}
		name := strings.Trim(strings.TrimSpace(item[:i]), `"`)
		n, err := strconv.ParseFloat(strings.TrimSpace(item[i+1:]), 64)
		if err != nil || name == "" {
			return fmt.Errorf("%q is not name = weight", item)
		}
		out[name] = n
	}
	*w = out
	return nil
}

// HardwareMap holds the hardware weights.
type HardwareMap map[string]Hardware

func (h *HardwareMap) setKnob(raw string) error {
	var w Weights
	if err := w.setKnob(raw); err != nil {
		return err
	}
	out := HardwareMap{}
	for name, v := range w {
		out[name] = Hardware{Weight: v}
	}
	*h = out
	return nil
}

// SubmitLines are submit commands, one "command = value" per line. Blank lines
// and lines starting with # are skipped.
type SubmitLines map[string]string

func (s *SubmitLines) setKnob(raw string) error {
	out := SubmitLines{}
	for line := range strings.SplitSeq(raw, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if k = strings.TrimSpace(k); !ok || k == "" {
			return fmt.Errorf("%q is not command = value", line)
		}
		out[k] = strings.TrimSpace(v)
	}
	*s = out
	return nil
}

// unused lists the knobs with the router's prefixes that nothing read: most
// often a misspelling, or a model left out of LLM_ROUTER_MODELS.
// daemonKnobs are the LLM_ROUTER_<name> knobs that condor_master and the
// daemon library read, as they do for every daemon.
var daemonKnobs = []string{
	"ARGS", "ENVIRONMENT", "LOG", "DEBUG", "LOG_ON_OPEN", "NAME", "ATTRS", "EXPRS",
	"UPDATE_INTERVAL", "USE_SHARED_PORT", "ADDRESS_FILE", "AUDIT", "AUDIT_LOG",
	"NOT_RESPONDING_TIMEOUT",
}

func (s *source) unused() []string {
	var out []string
	for _, k := range s.h.Keys() {
		u := strings.ToUpper(k)
		if strings.HasPrefix(u, Subsystem+".") {
			u = strings.TrimPrefix(u, Subsystem+".")
		}
		if !strings.HasPrefix(u, routerPrefix) && !strings.HasPrefix(u, modelPrefix) && !strings.HasPrefix(u, deploymentPrefix) {
			continue
		}
		if rest, ok := strings.CutPrefix(u, routerPrefix); ok && slices.Contains(daemonKnobs, rest) {
			continue
		}
		if !s.used[u] {
			out = append(out, k+" is set but not used")
		}
	}
	slices.Sort(out)
	return out
}
