package budget

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Nanos is an amount of money in nano-dollars.
type Nanos int64

// maxCap keeps every counter exact in Lua, whose numbers are doubles.
const maxCap Nanos = 1 << 53

// Policy is a validated pricing and tier configuration.
type Policy struct {
	prices map[string]price
	bounds map[string]InputBounds
	// routes already holds each priced model's implicit one-target route.
	routes    map[string][]Target
	providers []string
	apps      map[string]app
}

// Target is one priced model and the provider endpoint that serves it.
type Target struct {
	// Provider is an endpoint name, such as "openai".
	Provider string
	// Model is the provider's model id, a key of the policy's models.
	Model string
}

// Route returns the targets for what a client sent as model, in fallback order, or nil
// when the policy knows no such name.
func (p *Policy) Route(name string) []Target { return p.routes[name] }

// Providers lists every endpoint name the policy's models use, sorted.
func (p *Policy) Providers() []string { return p.providers }

// InputBounds are a model's constants in the byte bound on input tokens.
type InputBounds struct {
	// ImageTokens is the most input tokens one image can cost.
	ImageTokens int64
	// SegmentTokens is the most tokens the provider adds around each message, content
	// part, tool and tool call, beyond the bytes the request spells out.
	SegmentTokens int64
	// BaseTokens is the most tokens the provider adds once per request.
	BaseTokens int64
}

// InputBounds returns the model's bounds, or zeros for a model the policy doesn't price,
// which Admit refuses anyway.
func (p *Policy) InputBounds(model string) InputBounds { return p.bounds[model] }

func (p *Policy) HasApp(name string) bool {
	_, ok := p.apps[name]
	return ok
}

// price is per token.
type price struct{ input, cachedInput, cacheWriteInput, output Nanos }

type app struct {
	defaultTier string
	tiers       []tier
}

type tier struct {
	name                string
	emission, tolerance time.Duration
	dayCap, monthCap    Nanos
	defaultOut, maxOut  int64
	models              []string
}

type policyFile struct {
	Models map[string]struct {
		Provider        string `yaml:"provider"`
		Input           string `yaml:"input"`
		CachedInput     string `yaml:"cached_input"`
		CacheWriteInput string `yaml:"cache_write_input"`
		Output          string `yaml:"output"`
		ImageTokens     *int64 `yaml:"image_token_cap"`
		SegmentTokens   *int64 `yaml:"segment_overhead_tokens"`
		BaseTokens      *int64 `yaml:"base_overhead_tokens"`
	} `yaml:"models"`
	Routes map[string][]string `yaml:"routes"`
	Apps   map[string]struct {
		DefaultTier string              `yaml:"default_tier"`
		Tiers       map[string]tierFile `yaml:"tiers"`
	} `yaml:"apps"`
}

type tierFile struct {
	Rate struct {
		Requests int64         `yaml:"requests"`
		Per      time.Duration `yaml:"per"`
		Burst    int64         `yaml:"burst"`
	} `yaml:"rate"`
	DailyCap         string `yaml:"daily_cap"`
	MonthlyCap       string `yaml:"monthly_cap"`
	CompletionTokens struct {
		Default int64 `yaml:"default"`
		Max     int64 `yaml:"max"`
	} `yaml:"completion_tokens"`
	Models []string `yaml:"models"`
}

// ParsePolicy reads a YAML policy. Prices are dollars per million tokens and caps are
// dollars, both as decimal strings, and both must convert exactly to whole nano-dollars.
func ParsePolicy(data []byte) (*Policy, error) {
	var f policyFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	p := &Policy{prices: map[string]price{}, bounds: map[string]InputBounds{}, routes: map[string][]Target{}, apps: map[string]app{}}
	// own is each model's implicit route target, which a route of the same name replaces.
	own := map[string]Target{}
	for name, m := range f.Models {
		field := "models." + name
		provider := cmp.Or(m.Provider, "openai")
		if !providerName.MatchString(provider) {
			return nil, fmt.Errorf("policy: %s.provider: %q must match %s", field, provider, providerName)
		}
		if !slices.Contains(p.providers, provider) {
			p.providers = append(p.providers, provider)
		}
		own[name] = Target{provider, name}
		p.routes[name] = []Target{own[name]}
		var pr price
		var err error
		if pr.input, err = parsePrice(m.Input, field+".input"); err != nil {
			return nil, err
		}
		if pr.output, err = parsePrice(m.Output, field+".output"); err != nil {
			return nil, err
		}
		pr.cachedInput, pr.cacheWriteInput = pr.input, pr.input
		if m.CachedInput != "" {
			if pr.cachedInput, err = parsePrice(m.CachedInput, field+".cached_input"); err != nil {
				return nil, err
			}
		}
		if m.CacheWriteInput != "" {
			if pr.cacheWriteInput, err = parsePrice(m.CacheWriteInput, field+".cache_write_input"); err != nil {
				return nil, err
			}
		}
		p.prices[name] = pr
		var b InputBounds
		if b.ImageTokens, err = parseBound(m.ImageTokens, 1, field+".image_token_cap"); err != nil {
			return nil, err
		}
		if b.SegmentTokens, err = parseBound(m.SegmentTokens, 0, field+".segment_overhead_tokens"); err != nil {
			return nil, err
		}
		if b.BaseTokens, err = parseBound(m.BaseTokens, 0, field+".base_overhead_tokens"); err != nil {
			return nil, err
		}
		p.bounds[name] = b
	}
	slices.Sort(p.providers)
	for name, models := range f.Routes {
		field := "routes." + name
		if len(models) < 1 || len(models) > 4 {
			return nil, fmt.Errorf("policy: %s: a route has 1 to 4 targets, not %d", field, len(models))
		}
		var route []Target
		for i, m := range models {
			if _, ok := own[m]; !ok {
				return nil, fmt.Errorf("policy: %s: %q has no price under models", field, m)
			}
			if slices.Contains(models[:i], m) {
				return nil, fmt.Errorf("policy: %s: %q is listed twice", field, m)
			}
			route = append(route, own[m])
		}
		p.routes[name] = route
	}
	if len(f.Apps) == 0 {
		return nil, errors.New("policy: apps: at least one app is required")
	}
	for name, a := range f.Apps {
		field := "apps." + name
		// The app name is part of every Redis key's hash tag.
		if name == "" || strings.ContainsAny(name, ":{}") {
			return nil, fmt.Errorf("policy: %s: app names can't be empty or contain ':', '{' or '}'", field)
		}
		if _, ok := a.Tiers[a.DefaultTier]; !ok {
			return nil, fmt.Errorf("policy: %s.default_tier: %q is not one of the app's tiers", field, a.DefaultTier)
		}
		out := app{defaultTier: a.DefaultTier}
		for tierName, tf := range a.Tiers {
			t, err := p.parseTier(tierName, tf, field+".tiers."+tierName)
			if err != nil {
				return nil, err
			}
			out.tiers = append(out.tiers, t)
		}
		slices.SortFunc(out.tiers, func(a, b tier) int { return strings.Compare(a.name, b.name) })
		p.apps[name] = out
	}
	return p, nil
}

func (p *Policy) parseTier(name string, tf tierFile, field string) (tier, error) {
	t := tier{name: name, models: tf.Models}
	r := tf.Rate
	if r.Requests < 1 || r.Per <= 0 || r.Burst < 1 {
		return t, fmt.Errorf("policy: %s.rate: requests and burst must be at least 1 and per must be positive", field)
	}
	// Rounding the interval up to whole microseconds never admits faster than configured.
	ns := (r.Per-1)/time.Duration(r.Requests) + 1
	t.emission = (ns + time.Microsecond - 1) / time.Microsecond * time.Microsecond
	// reserve.lua admits floor(tolerance/emission)+1 requests at once, so a burst of B
	// requests needs a tolerance of B-1 intervals.
	tol, ok := mul(r.Burst-1, int64(t.emission))
	if !ok {
		return t, fmt.Errorf("policy: %s.rate.burst: %d is too large", field, r.Burst)
	}
	t.tolerance = time.Duration(tol)
	var err error
	if t.dayCap, err = parseCap(tf.DailyCap, field+".daily_cap"); err != nil {
		return t, err
	}
	if t.monthCap, err = parseCap(tf.MonthlyCap, field+".monthly_cap"); err != nil {
		return t, err
	}
	ct := tf.CompletionTokens
	if ct.Default < 1 || ct.Max < ct.Default {
		return t, fmt.Errorf("policy: %s.completion_tokens: need 1 <= default <= max", field)
	}
	t.defaultOut, t.maxOut = ct.Default, ct.Max
	if len(tf.Models) == 0 {
		return t, fmt.Errorf("policy: %s.models: at least one model is required", field)
	}
	for _, name := range tf.Models {
		route, ok := p.routes[name]
		if !ok {
			return t, fmt.Errorf("policy: %s.models: %q is neither a route nor a priced model", field, name)
		}
		for _, target := range route {
			worst, ok := mul(t.maxOut, int64(p.prices[target.Model].output))
			if !ok || Nanos(worst) > min(t.dayCap, t.monthCap) {
				return t, fmt.Errorf("policy: %s.completion_tokens.max: %d output tokens of %s cost more than the daily or monthly cap", field, t.maxOut, target.Model)
			}
		}
	}
	return t, nil
}

// maxBound keeps the input bound of a 20 MiB request far from int64 overflow.
const maxBound = 1 << 20

func parseBound(v *int64, least int64, field string) (int64, error) {
	if v == nil {
		return 0, fmt.Errorf("policy: %s: required", field)
	}
	if *v < least || *v > maxBound {
		return 0, fmt.Errorf("policy: %s: %d is outside %d to %d tokens", field, *v, least, maxBound)
	}
	return *v, nil
}

func parsePrice(s, field string) (Nanos, error) {
	n, err := parseDecimal(s, 3)
	if err != nil {
		return 0, fmt.Errorf("policy: %s: dollars per million tokens, in whole nano-dollars per token: %w", field, err)
	}
	return Nanos(n), nil
}

func parseCap(s, field string) (Nanos, error) {
	n, err := parseDecimal(s, 9)
	if err != nil {
		return 0, fmt.Errorf("policy: %s: dollars, in whole nano-dollars: %w", field, err)
	}
	if Nanos(n) > maxCap {
		return 0, fmt.Errorf("policy: %s: %q is above 2^53 nano-dollars", field, s)
	}
	return Nanos(n), nil
}

var providerName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

var decimal = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// parseDecimal returns s * 10^exp, failing unless that is a whole int64.
func parseDecimal(s string, exp int64) (int64, error) {
	if !decimal.MatchString(s) {
		return 0, fmt.Errorf("%q is not a decimal number like \"0.75\"", s)
	}
	r, _ := new(big.Rat).SetString(s)
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(exp), nil)))
	if !r.IsInt() {
		return 0, fmt.Errorf("%q has more than %d decimal places", s, exp)
	}
	if !r.Num().IsInt64() {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return r.Num().Int64(), nil
}

// mul multiplies two non-negative numbers, reporting false on overflow.
func mul(a, b int64) (int64, bool) {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	return int64(lo), hi == 0 && lo <= math.MaxInt64
}
