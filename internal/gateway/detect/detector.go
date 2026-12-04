// Package detect is the gateway's pluggable PII/PHI detection seam: one
// interface, engines behind it (in-process regex now, Presidio sidecar,
// managed DLP later), composed into an ordered chain with span merging.
package detect

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Span is one detected sensitive value: offsets into the scanned text plus
// type and provenance. Never carries the value itself.
type Span struct {
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Type       string  `json:"type"`
	Confidence float64 `json:"confidence"`
	Detector   string  `json:"detector"`
}

// Detector is implemented by every engine.
type Detector interface {
	Name() string
	Detect(ctx context.Context, text string) ([]Span, error)
}

// Chain runs engines in order (fast deterministic floor first), each under
// its own timeout, and merges overlapping spans. Engine errors are collected,
// not fatal — the caller decides what an error means via FAIL_MODE.
type Chain struct {
	Detectors []Detector
	Timeout   time.Duration
	// allow holds map[type]set(lowercased term) from the pattern pack's
	// allow_list rules. Swapped atomically so a hot-reload never tears.
	allow atomic.Value
}

// typeGuards are engine-independent validators applied to every span by
// claimed type: an engine claiming SSN inside ORD-123-45-6789 is overruled
// the same way whichever engine claimed it (Presidio's context boosting has
// no hyphen-adjacency notion; ours does).
var typeGuards = map[string]func(text string, start, end int) bool{
	"SSN":         notHyphenAdjacent,
	"CREDIT_CARD": luhnValid,
	"IP":          validOctets,
	"IBAN":        ibanMod97,
	// spaCy reads "ORD-290" as the airport code → LOCATION → ADDRESS; a real
	// address never sits glued to a hyphenated identifier.
	"ADDRESS": notHyphenAdjacent,
}

// SetPatternPack installs the chain-level half of a pattern pack: the
// allow-list entries. It lives here rather than in one engine because
// suppression must overrule whichever engine made the claim, exactly like
// typeGuards — a term the owner has ruled a false positive must not come back
// because a different detector found it.
func (c *Chain) SetPatternPack(rules []PatternRule) {
	allow := map[string]map[string]struct{}{}
	for _, r := range rules {
		if r.Kind != "allow_list" || len(r.AllowList) == 0 {
			continue
		}
		set, ok := allow[r.Type]
		if !ok {
			set = map[string]struct{}{}
			allow[r.Type] = set
		}
		for _, term := range r.AllowList {
			set[strings.ToLower(term)] = struct{}{}
		}
	}
	c.allow.Store(allow)
}

// allowed reports whether this exact span text has been ruled a false positive
// for this type. Matching is on the span's own text, case-insensitively: an
// allow-list entry suppresses the term, never a region of the document, so it
// cannot be used to smuggle real PII past the filter by neighbouring it.
func (c *Chain) allowed(typ, span string) bool {
	v := c.allow.Load()
	if v == nil {
		return false
	}
	set, ok := v.(map[string]map[string]struct{})[typ]
	if !ok {
		return false
	}
	_, hit := set[strings.ToLower(span)]
	return hit
}

// Run returns merged, guard-validated spans plus one error per failed engine.
func (c *Chain) Run(ctx context.Context, text string) ([]Span, []error) {
	var all []Span
	var errs []error
	for _, d := range c.Detectors {
		dctx, cancel := context.WithTimeout(ctx, c.Timeout)
		spans, err := d.Detect(dctx, text)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name(), err))
			continue
		}
		for _, sp := range spans {
			if c.admit(text, sp) {
				all = append(all, sp)
			}
		}
	}
	return Merge(all), errs
}

// admit applies the engine-independent half of the chain to one claimed span:
// the type guards and the allow list. Run and RunLocal share it, so a span the
// request side would overrule is overruled on the response side too.
func (c *Chain) admit(text string, sp Span) bool {
	if guard, ok := typeGuards[sp.Type]; ok && !guard(text, sp.Start, sp.End) {
		return false
	}
	if sp.Start >= 0 && sp.End <= len(text) && c.allowed(sp.Type, text[sp.Start:sp.End]) {
		return false
	}
	return true
}

// Extent is the byte range of one raw pattern match, before any validator or
// guard has ruled on it.
type Extent struct{ Start, End int }

// local is implemented by an engine that runs inside the gateway process: no
// network hop, no timeout, no failure mode. The response guard is limited to
// these — it rescans a sliding window on every streamed delta, and a sidecar
// round trip per delta is a latency bill no stream survives.
//
// DetectLocal also returns every raw match, including the ones its validators
// rejected. The guard needs them to choose where its window may start: a scan
// that begins in the middle of what an earlier scan matched pairs the text up
// differently and reaches a different verdict (see ScanLocal's caller).
type local interface {
	DetectLocal(text string) (spans []Span, raw []Extent)
}

// HasLocal reports whether the chain carries at least one in-process engine,
// i.e. whether ScanLocal can find anything at all.
func (c *Chain) HasLocal() bool {
	for _, d := range c.Detectors {
		if _, ok := d.(local); ok {
			return true
		}
	}
	return false
}

// ScanLocal runs only the in-process engines, with the same guards and allow
// list as Run, and returns the raw match extents beside the admitted spans. It
// cannot fail, so it returns no errors: the response guard has no
// detector-outage state to reason about.
func (c *Chain) ScanLocal(text string) (spans []Span, raw []Extent) {
	var all []Span
	for _, d := range c.Detectors {
		ld, ok := d.(local)
		if !ok {
			continue
		}
		found, extents := ld.DetectLocal(text)
		raw = append(raw, extents...)
		for _, sp := range found {
			if c.admit(text, sp) {
				all = append(all, sp)
			}
		}
	}
	return Merge(all), raw
}

// RunLocal is ScanLocal for a caller that holds the whole text and so has no
// use for the raw extents.
func (c *Chain) RunLocal(text string) []Span {
	spans, _ := c.ScanLocal(text)
	return spans
}

// Merge sorts spans and collapses overlaps: the union wins the extent, the
// higher confidence wins type and provenance.
func Merge(spans []Span) []Span {
	if len(spans) < 2 {
		return spans
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].Start != spans[j].Start {
			return spans[i].Start < spans[j].Start
		}
		return spans[i].End > spans[j].End
	})
	out := spans[:1]
	for _, sp := range spans[1:] {
		last := &out[len(out)-1]
		if sp.Start >= last.End {
			out = append(out, sp)
			continue
		}
		if sp.End > last.End {
			last.End = sp.End
		}
		if sp.Confidence > last.Confidence {
			last.Type, last.Detector, last.Confidence = sp.Type, sp.Detector, sp.Confidence
		}
	}
	return out
}
