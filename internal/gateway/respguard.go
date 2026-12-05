package gateway

// The response guard: response-side enforcement, off unless
// GATEWAY_RESPONSE_GUARD=on. The request pipeline keeps a caller's PII away
// from the vendor; this keeps PII the *vendor* produced — a record a tool
// fetched, a document the model quoted, something it memorized — away from the
// caller.
//
// The hard case is a stream. A reply arrives a few characters per SSE delta,
// so a value is routinely split across events ("900-1", "2-345", "6") and no
// single delta contains anything a detector would recognize. The guard
// therefore never scans a delta: it scans a sliding window of reassembled
// text and releases only the part that can no longer change its mind.
//
//	released ◄──────────────┐
//	… already sent │ left context │ pending text ……………………… │ holdback │
//	                 (kept, never   (scanned every delta;       (the newest
//	                  re-sent;       a span here is masked       bytes: a value
//	                  starts where   before release)             may still be
//	                  a fresh scan                               arriving)
//	                  agrees with
//	                  the whole one)
//
// The guarantee, stated as narrowly as it is true: a value the in-process
// detectors recognize, no longer than the holdback, is masked (or the stream
// cut) before one byte of it reaches the caller, however the vendor chunked
// it. The cost is equally plain: streamed text reaches the caller holdback
// bytes late, and the tail of each text block arrives in one final delta.
//
// Engines: in-process only (detect.Chain.RunLocal) — the regex tier, its type
// guards and the allow list. NER is not run on replies, streamed or not:
// a sidecar call per delta is not a latency a stream survives, and running it
// only on unstreamed replies would make coverage depend on a flag the caller
// sets.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jchigg2000-git/air-traffic/internal/gateway/detect"
	"github.com/jchigg2000-git/air-traffic/internal/gateway/redact"
	"github.com/jchigg2000-git/air-traffic/internal/model"
)

const (
	// maxHoldFactor bounds, as a multiple of the holdback, the two things
	// that could otherwise grow for the whole stream: one still-extending
	// span held at the tail (an "email" whose domain never ends), and the
	// left context kept across a run with no place to restart a scan.
	maxHoldFactor = 8
	// fallbackContextBytes is the left context kept when such a run forces a
	// blind cut (see syncPoint).
	fallbackContextBytes = 64
	// maxGuardedJSONBytes is the largest unstreamed reply the guard will
	// parse. Larger is unguardable rather than relayed unscanned.
	maxGuardedJSONBytes = 4 << 20
)

// maxHeldEventBytes bounds the events an Anthropic stream holds behind a
// text block's tail while it waits for the next block's text — the same
// ceiling as an unstreamed reply. Past it the run of text ends there (see
// anthropicEventGuard), as if a block of another type had arrived. A variable
// so a test can lower it.
var maxHeldEventBytes = maxGuardedJSONBytes

// responseGuard is one request's response-side filter: the text channels of
// the reply (one per OpenAI choice; one per run of consecutive Anthropic text
// blocks), and what was found in them.
type responseGuard struct {
	chain    *detect.Chain
	action   string // mask | block | detect
	holdback int

	channels map[string]*textChannel
	// received counts the streamed text bytes added per field path, so a
	// field that resumes a path reports offsets from the start of its text.
	received   map[string]int
	redactions []Redaction
	scanTime   time.Duration
	// blocked is set when action is block and a detection became releasable.
	// From then on nothing more is released.
	blocked bool
	// unscanned is set when part of a streamed reply had to go out without
	// being scanned (a tool call's input larger than the guard will hold).
	// The stream treats it as unguardable: refused under fail-closed,
	// relayed and flagged under fail-open.
	unscanned bool
	// runCut is set when a streamed reply's run of text was ended by the
	// hold cap while it still held text: a value split across that point was
	// scanned as two halves, either of which may pass. The reply is flagged
	// unguardable and relayed under either fail mode — whether fail-closed
	// should refuse it is an open question (ROADMAP GATEWAY-8).
	runCut bool
}

// textChannel is one reassembled run of reply text: a single field, or, for
// Anthropic, a run of consecutive text blocks. A client shows those blocks as
// one text, and citations split a reply into blocks at arbitrary points, so a
// value can end one block and finish in the next. Scanning the run as one
// text is what catches it.
type textChannel struct {
	// ctx is a tail of the ORIGINAL text already released (never the masked
	// form — the detector must see what the vendor sent), starting at a point
	// where a fresh scan agrees with a scan of the whole text (syncPoint).
	// pending is received and not yet released.
	ctx     string
	pending string
	// fields are the reply fields pending's bytes belong to, oldest first.
	// Their held counts add up to len(pending). Only the last can still be
	// receiving text; an earlier one is a block that has ended with its tail
	// still held.
	fields []*heldField
}

// heldField is one reply field's share of a channel.
type heldField struct {
	path  string
	index int
	// held is how many bytes of the channel's pending text belong to this
	// field. released counts this field's original bytes already sent, which
	// is what turns a window offset into an offset into the field.
	held     int
	released int
	ended    bool // no more text will arrive for it
}

// piece is released text for one field.
type piece struct {
	path  string
	index int
	field *heldField
	text  string
	// done: the field has ended and every byte of it has been released, so
	// whatever the vendor sent after it may go out now.
	done bool
}

func joinPieces(ps []piece) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(p.text)
	}
	return b.String()
}

// responseGuardFor returns a guard for a reply to a request that resolved to
// action, or nil when replies are relayed untouched: the guard is off, or the
// action is one that scans nothing.
func (s *Server) responseGuardFor(action string) *responseGuard {
	if !s.cfg.ResponseGuard {
		return nil
	}
	switch action {
	case actionMask, actionBlock, actionDetect:
	default:
		return nil
	}
	return &responseGuard{
		chain: s.chain, action: action, holdback: s.cfg.ResponseHoldback,
		channels: map[string]*textChannel{},
	}
}

// add appends streamed text for one field to the channel named key and
// returns what may be sent now. Text for a field other than the channel's
// last one starts a new field and ends the previous one.
func (g *responseGuard) add(key, path string, index int, delta string) []piece {
	if delta == "" {
		// Nothing to scan, and no field to open: a field holding no bytes
		// still has to be walked on every release until the run ends, so a
		// stream of empty blocks would make each release slower than the last.
		return nil
	}
	ch, ok := g.channels[key]
	if !ok {
		ch = &textChannel{}
		g.channels[key] = ch
	}
	var last *heldField
	if n := len(ch.fields); n > 0 {
		last = ch.fields[n-1]
	}
	if last == nil || last.ended || last.path != path {
		if last != nil {
			last.ended = true
		}
		// A field resuming a path that already had text (an OpenAI choice's
		// content after a tool call) counts its offsets on from there, as
		// the unstreamed guard counts them from the start of the text.
		last = &heldField{path: path, index: index, released: g.received[path]}
		ch.fields = append(ch.fields, last)
	}
	if g.received == nil {
		g.received = map[string]int{}
	}
	g.received[path] += len(delta)
	ch.pending += delta
	last.held += len(delta)
	return g.release(ch, false)
}

// end marks the field at path finished. Its tail stays held — the next field
// in the channel may yet complete a value it ends with — and comes out with
// the next field's text or at flush. What end returns is only ever pieces
// that became done.
func (g *responseGuard) end(key, path string) []piece {
	ch, ok := g.channels[key]
	if !ok {
		return nil
	}
	for _, f := range ch.fields {
		if f.path == path {
			f.ended = true
		}
	}
	return g.release(ch, false)
}

// push adds streamed text to a single-field channel and returns what may be
// sent now.
func (g *responseGuard) push(path string, index int, delta string) string {
	return joinPieces(g.add(path, path, index, delta))
}

// flushPieces ends a channel and returns everything it was still holding.
func (g *responseGuard) flushPieces(key string) []piece {
	ch, ok := g.channels[key]
	if !ok {
		return nil
	}
	delete(g.channels, key)
	for _, f := range ch.fields {
		f.ended = true
	}
	return g.release(ch, true)
}

// flush is flushPieces for a single-field channel.
func (g *responseGuard) flush(path string) string {
	return joinPieces(g.flushPieces(path))
}

// whole scans a complete text field (an unstreamed reply) in one pass.
func (g *responseGuard) whole(path string, text string) string {
	ch := &textChannel{pending: text, fields: []*heldField{{path: path, held: len(text), ended: true}}}
	return joinPieces(g.release(ch, true))
}

// open lists the keys of the channels still holding text, in a stable order.
func (g *responseGuard) open() []string {
	out := make([]string, 0, len(g.channels))
	first := map[string]int{}
	for key, ch := range g.channels {
		out = append(out, key)
		if len(ch.fields) > 0 {
			first[key] = ch.fields[0].index
		}
	}
	sort.Slice(out, func(i, j int) bool { return first[out[i]] < first[out[j]] })
	return out
}

// release scans the channel's window and returns the text that is safe to
// send: everything up to the holdback, never cutting through a detected span.
// final releases the lot — the text is complete, so nothing can still arrive
// to extend or overrule a match.
func (g *responseGuard) release(ch *textChannel, final bool) []piece {
	if g.blocked {
		return nil
	}
	base := len(ch.ctx)
	window := ch.ctx + ch.pending
	cut := len(window)
	if !final {
		cut -= g.holdback
	}

	var spans []detect.Span
	var raw []detect.Extent
	if cut > base {
		started := time.Now()
		spans, raw = g.chain.ScanLocal(window)
		g.scanTime += time.Since(started)
	}

	if !final && cut > base {
		for _, sp := range spans {
			if sp.Start < cut && cut < sp.End {
				// A match reaching into the holdback may still be growing, or
				// may yet be overruled by what follows it (123-45-6789 is an
				// SSN until "-0042" arrives). Hold all of it.
				if len(window)-sp.Start > g.holdback*maxHoldFactor {
					cut = sp.End // runaway match: stop holding
				} else {
					cut = sp.Start
				}
				break // spans are merged, so at most one can straddle
			}
		}
		for cut > base && cut < len(window) && !utf8.RuneStart(window[cut]) {
			cut--
		}
	}
	// Nothing has aged out of the holdback yet: release no text, but a field
	// that ended with nothing held may still be done.
	cut = max(cut, base)

	var apply []detect.Span
	for _, sp := range spans {
		if sp.End <= base || sp.Start >= cut || sp.End > cut {
			continue // already released, or still held
		}
		// A match that began in already-released text is a value longer than
		// the holdback: its head is gone. Mask and report what is left.
		sp.Start = max(sp.Start, base)
		apply = append(apply, sp)
	}

	pieces, found := ch.split(window, base, cut, apply, g.action == actionMask)
	g.redactions = append(g.redactions, found...)
	if len(found) > 0 && g.action == actionBlock {
		g.blocked = true
		return nil
	}
	if cut > base {
		ch.ctx = window[syncPoint(window, raw, cut, g.holdback*maxHoldFactor):cut]
		ch.pending = window[cut:]
	}
	return pieces
}

// split hands window[base:cut] out to the fields it belongs to, masking (when
// mask is set) and reporting each applied span in the field it falls in.
//
// A span that crosses from one field into the next is reported once per
// field, each part with offsets into its own field: there is no single path
// for it. The first part becomes the placeholder and the rest is removed, so
// a client that joins the blocks reads one "[SSN]" where one value was. Two
// fields with the same path are one text (an OpenAI choice's content, resumed
// after a tool call): a span across them is reported once.
//
// It drops the fields that are done and returns one piece per field that
// released text or became done, in order.
func (ch *textChannel) split(window string, base, cut int, apply []detect.Span, mask bool) ([]piece, []Redaction) {
	var (
		pieces  []piece
		found   []Redaction
		kept    []*heldField
		settled = true // every earlier field is done
		off     = base
		// reported maps a span of apply to its report in found.
		reported = map[int]int{}
	)
	for _, f := range ch.fields {
		start := off
		off += f.held
		n := max(0, min(off, cut)-start)
		text := window[start : start+n]

		type edit struct {
			start, end int
			with       string
		}
		var edits []edit
		for k, sp := range apply {
			a, b := max(sp.Start, start), min(sp.End, start+n)
			if a >= b {
				continue
			}
			if i, ok := reported[k]; ok && found[i].Path == f.path {
				// The same field again (an OpenAI choice's text resumed after a
				// tool call): one value, one report, its end in this part.
				found[i].End = f.released + b - start
				edits = append(edits, edit{a - start, b - start, ""})
				continue
			}
			reported[k] = len(found)
			found = append(found, Redaction{
				Path: f.path, Type: sp.Type,
				Start: f.released + a - start, End: f.released + b - start,
				Detector: sp.Detector, Confidence: sp.Confidence,
			})
			with := ""
			if a == sp.Start {
				with = redact.Mask(window[a:b], []detect.Span{{Start: 0, End: b - a, Type: sp.Type}})
			}
			edits = append(edits, edit{a - start, b - start, with})
		}
		if mask {
			for i := len(edits) - 1; i >= 0; i-- { // spans are in order; edit back to front
				e := edits[i]
				text = text[:e.start] + e.with + text[e.end:]
			}
		}
		f.released += n
		f.held -= n

		done := settled && f.ended && f.held == 0
		if n > 0 || done {
			pieces = append(pieces, piece{path: f.path, index: f.index, field: f, text: text, done: done})
		}
		if !done {
			settled = false
			kept = append(kept, f)
		}
	}
	ch.fields = kept
	return pieces, found
}

// syncPoint chooses where the next scan window starts: the latest position at
// or before cut from which a scan of window[p:] reaches the same verdicts as
// the scan of the whole field did. That is not "the last N bytes". A regex
// scan resumes where its previous match ended, so a window that starts inside
// a run of matchable text pairs it up differently: begin one group into
// "4111 1111 1111 1111 5500 0000 0000 0004 …" and every 16-digit pairing
// straddles two cards, fails its checksum, and the cards go out unmasked.
//
// Two conditions make a position safe. No raw match — validated or not, from
// any pattern — crosses it, so both scans are between matches there. And the
// byte before it is ASCII punctuation or whitespace other than a hyphen, so a
// word-boundary assertion and the hyphen-adjacency guard see the same thing
// at the start of the window as they did mid-text.
//
// The window's own start is always safe (by induction from the start of the
// field), so when nothing later qualifies the context is simply kept. Only a
// run longer than limit with no safe position at all — a kilobyte of base64,
// say — forces a blind cut, and there the guarantee degrades to best effort
// rather than the scan cost growing with the reply.
func syncPoint(window string, raw []detect.Extent, cut, limit int) int {
	lo := max(1, cut-limit)
	crossed := make([]bool, cut-lo+1) // crossed[i]: a raw match crosses lo+i
	for _, m := range raw {
		for p := max(m.Start+1, lo); p < m.End && p <= cut; p++ {
			crossed[p-lo] = true
		}
	}
	for p := cut; p >= lo; p-- {
		if !crossed[p-lo] && isSeparator(window[p-1]) {
			return p
		}
	}
	if lo == 1 {
		return 0
	}
	p := cut - fallbackContextBytes
	for p < cut && !utf8.RuneStart(window[p]) {
		p++
	}
	return p
}

// isSeparator reports whether b is an ASCII byte that is neither a regex word
// character nor a hyphen.
func isSeparator(b byte) bool {
	switch {
	case b >= 0x80, b == '-', b == '_':
		return false
	case b >= '0' && b <= '9', b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z':
		return false
	}
	return true
}

// fill writes the guard's findings onto the request report.
func (g *responseGuard) fill(a *RequestAudit) {
	if a.ResponseGuard == "" {
		a.ResponseGuard = model.ResponseScanned
	}
	a.ResponseRedactions = g.redactions
	if len(g.redactions) > 0 {
		a.ResponseAction = g.action
	}
	a.ResponseAddedLatencyMS = g.scanTime.Milliseconds()
}

func (g *responseGuard) blockMessage() string {
	return "response blocked by gateway policy: detected " + typeSummary(g.redactions)
}

// ---- unstreamed replies ----

// relayGuardedJSON scans a complete JSON reply and relays it masked, refuses
// it (block), or relays it untouched (detect, or nothing found — a reply the
// guard did not change goes out byte-for-byte). It records the report itself.
func (s *Server) relayGuardedJSON(w http.ResponseWriter, resp *http.Response, d dialect, g *responseGuard, audit *RequestAudit, start time.Time) {
	record := func(tokensIn, tokensOut int64) {
		audit.LatencyMS = time.Since(start).Milliseconds()
		s.record(*audit, tokensIn, tokensOut)
	}

	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxGuardedJSONBytes+1))
	var doc map[string]any
	parsed := false
	if err == nil && len(buf) <= maxGuardedJSONBytes && !encoded(resp.Header) {
		doc, parsed = decodeObject(buf)
	}
	if !parsed {
		// Not scanned, and said so. A gate that quietly opens is worse than
		// none, so fail-closed refuses the reply; fail-open relays it flagged.
		audit.ResponseGuard = model.ResponseUnguardable
		if s.cfg.FailMode == "closed" {
			audit.UpstreamStatus = 0
			audit.GatewayStatus = http.StatusBadGateway
			audit.Error = model.GatewayErrResponseUnguardable
			record(0, 0)
			d.writeErr(w, http.StatusBadGateway, "api_error",
				"response guard could not read the upstream reply and GATEWAY_FAIL_MODE=closed")
			return
		}
		copyResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(buf)
		_, _ = io.Copy(w, resp.Body)
		record(0, 0)
		return
	}

	tokensIn, tokensOut := d.jsonUsage(buf)
	changed := d.guardJSON(g, doc)
	g.fill(audit)

	if g.blocked {
		// The vendor answered and billed the tokens; the caller gets a refusal
		// instead of the reply. 422 rather than 5xx so SDKs do not auto-retry a
		// request whose answer would be refused again.
		audit.UpstreamStatus = 0
		audit.GatewayStatus = http.StatusUnprocessableEntity
		record(tokensIn, tokensOut)
		d.writeErr(w, http.StatusUnprocessableEntity, "api_error", g.blockMessage())
		return
	}

	out := buf
	if changed && g.action != actionDetect {
		rewritten, err := encodeObject(doc)
		if err != nil {
			audit.UpstreamStatus = 0
			audit.GatewayStatus = http.StatusInternalServerError
			audit.Error = model.GatewayErrRewriteFailed
			record(tokensIn, tokensOut)
			d.writeErr(w, http.StatusInternalServerError, "api_error", "rewrite failed")
			return
		}
		out = rewritten
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(out); err != nil {
		s.log.Warn("response relay interrupted", "error", err)
	}
	record(tokensIn, tokensOut)
}

// encoded reports whether a body is still content-encoded. The proxy drops the
// caller's Accept-Encoding on a guarded request so the transport negotiates
// and undoes compression itself; anything still encoded here is unreadable.
func encoded(h http.Header) bool {
	enc := strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding")))
	return enc != "" && enc != "identity"
}

// anthropicGuardJSON scans the reply's text blocks as one text, as the stream
// guard does (see textChannel and anthropicEventGuard), so the two paths
// agree: a block of another type between two text blocks does not split the
// text. A tool call's input is scanned leaf by leaf (guardJSONLeaves).
func anthropicGuardJSON(g *responseGuard, doc map[string]any) (changed bool) {
	blocks, _ := doc["content"].([]any)
	texts := map[int]map[string]any{} // block index -> the text block
	out := map[int]string{}
	collect := func(ps []piece) {
		for _, p := range ps {
			out[p.index] += p.text
		}
	}
	for i, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		if bm["type"] != "text" {
			if in, ok := bm["input"]; ok {
				if v, c := guardJSONLeaves(g, in, anthropicInputPath(i)); c {
					bm["input"] = v
					changed = true
				}
			}
			continue
		}
		if text, ok := bm["text"].(string); ok {
			texts[i] = bm
			collect(g.add(anthropicTextRun, anthropicTextPath(i), i, text))
			collect(g.end(anthropicTextRun, anthropicTextPath(i)))
		}
		cites, _ := bm["citations"].([]any)
		for j, c := range cites {
			cm, _ := c.(map[string]any)
			changed = guardCitedText(g, i, j, cm) || changed
		}
	}
	collect(g.flushPieces(anthropicTextRun))
	for i, bm := range texts {
		if text := bm["text"].(string); out[i] != text {
			bm["text"] = out[i]
			changed = true
		}
	}
	return changed
}

// anthropicTextRun keys the one channel a reply's Anthropic text blocks share.
const anthropicTextRun = "content[].text"

// guardJSONLeaves scans every string leaf of a decoded JSON value — a tool
// call's input — as one whole text each, reported under path plus the leaf's
// key path. It returns the value with its leaves masked (when masking) and
// whether anything changed. Keys are walked in sorted order so the report is
// the same on every run. Object keys are not scanned, only values, as on the
// request side (walkJSONStrings). There is no depth limit: the value has
// already been through the JSON decoder, which has its own.
func guardJSONLeaves(g *responseGuard, v any, path string) (any, bool) {
	switch node := v.(type) {
	case string:
		out := g.whole(path, node)
		return out, out != node
	case map[string]any:
		keys := make([]string, 0, len(node))
		for k := range node {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		changed := false
		for _, k := range keys {
			if nv, c := guardJSONLeaves(g, node[k], path+"."+k); c {
				node[k] = nv
				changed = true
			}
		}
		return node, changed
	case []any:
		changed := false
		for i := range node {
			if nv, c := guardJSONLeaves(g, node[i], fmt.Sprintf("%s[%d]", path, i)); c {
				node[i] = nv
				changed = true
			}
		}
		return node, changed
	}
	return v, false
}

// guardToolInputJSON scans a tool call's input given as a JSON string — an
// Anthropic stream's input_json_delta fragments joined, an OpenAI call's
// function.arguments (streamed fragments joined, or whole) — and returns the
// input to send in its place, and whether it differs. Input that parses is
// walked leaf by leaf, as an unstreamed Anthropic reply's is; input that does
// not (a vendor that broke off mid-call) is scanned as one text, so nothing
// goes out unscanned.
func guardToolInputJSON(g *responseGuard, path, raw string) (string, bool) {
	if v, ok := decodeValue([]byte(raw)); ok {
		nv, changed := guardJSONLeaves(g, v, path)
		if !changed {
			return raw, false
		}
		out, err := encodeValue(nv)
		if err != nil {
			return raw, false
		}
		return string(out), true
	}
	out := g.whole(path, raw)
	return out, out != raw
}

// guardCitedText scans one Anthropic citation's cited_text. A citation quotes
// its source verbatim — a fetched page, a search result, a document — so
// relaying it beside a masked text block would hand back exactly what the mask
// removed (the logprobs argument). It always arrives whole, in one event, so
// it needs no holdback. Every location type (char, page, content block, search
// result, web search) carries cited_text; nothing else in a citation is
// scanned.
func guardCitedText(g *responseGuard, block, n int, citation map[string]any) bool {
	cited, ok := citation["cited_text"].(string)
	if !ok || cited == "" {
		return false
	}
	out := g.whole(anthropicCitationPath(block, n), cited)
	if out == cited {
		return false
	}
	citation["cited_text"] = out
	return true
}

func openAIGuardJSON(g *responseGuard, doc map[string]any) (changed bool) {
	choices, _ := doc["choices"].([]any)
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		changed = dropLogprobs(cm) || changed
		msg, ok := cm["message"].(map[string]any)
		if !ok {
			continue
		}
		index := jsonInt(cm["index"])
		if text, ok := msg["content"].(string); ok {
			if out := g.whole(openAITextPath(index), text); out != text {
				msg["content"] = out
				changed = true
			}
		}
		calls, _ := msg["tool_calls"].([]any)
		for j, c := range calls {
			tc, _ := c.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			switch args := fn["arguments"].(type) {
			case nil:
			case string:
				if out, diff := guardToolInputJSON(g, openAIArgumentsPath(index, j), args); diff {
					fn["arguments"] = out
					changed = true
				}
			default:
				// A vendor or proxy that sends the arguments as a JSON object
				// rather than a string: walked the same way, and relayed in
				// the shape it came in.
				if v, diff := guardJSONLeaves(g, args, openAIArgumentsPath(index, j)); diff {
					fn["arguments"] = v
					changed = true
				}
			}
		}
	}
	return changed
}

// The path a response redaction is reported under. A streamed reply and an
// unstreamed one name the same field the same way, so a consumer of the
// report never needs to know which it was.
func anthropicTextPath(index int) string  { return fmt.Sprintf("content[%d].text", index) }
func anthropicInputPath(index int) string { return fmt.Sprintf("content[%d].input", index) }
func anthropicCitationPath(block, n int) string {
	return fmt.Sprintf("content[%d].citations[%d].cited_text", block, n)
}
func openAITextPath(index int) string { return fmt.Sprintf("choices[%d].message.content", index) }
func openAIArgumentsPath(choice, call int) string {
	return fmt.Sprintf("choices[%d].message.tool_calls[%d].function.arguments", choice, call)
}

// dropLogprobs removes a choice's logprobs. They restate the reply token by
// token, so relaying them beside a masked reply would hand back exactly the
// text the mask removed.
func dropLogprobs(choice map[string]any) bool {
	if lp, ok := choice["logprobs"]; ok && lp != nil {
		choice["logprobs"] = nil
		return true
	}
	return false
}

// ---- streamed replies ----

// eventGuard is the per-dialect half of the stream guard: where the text
// lives in one SSE event, and how to say "here is some more" or "stopped" in
// that dialect's own framing.
type eventGuard interface {
	// event inspects one decoded data payload, rewriting its text in place. It
	// returns whole events to send first, and whether ev itself was modified.
	event(ev map[string]any) (before [][]byte, changed bool)
	// hold offers the guard the bytes of the event event just handled. It
	// keeps them (and returns true) when they have to wait behind text it is
	// still holding; they come out later, in order, ahead of what follows.
	hold(ev []byte) bool
	// finish returns the events that release whatever is still held.
	finish() [][]byte
	// refusal is the in-band error that ends a blocked stream.
	refusal(msg string) []byte
}

// sseGuard relays one SSE reply through a responseGuard. Events that carry no
// guarded text pass through byte-for-byte; events that do are re-encoded with
// only their text replaced, one out for one in, so event order and count are
// what the vendor sent plus one closing delta per text block.
type sseGuard struct {
	g          *responseGuard
	eg         eventGuard
	failClosed bool
	buf        []byte

	// stopped: the stream was ended by the guard (block, or unguardable under
	// fail-closed); nothing further is relayed. bypass: unguardable under
	// fail-open; the rest is relayed verbatim and the report says so.
	stopped     bool
	bypass      bool
	unguardable bool
}

// feed takes bytes as they arrive from the vendor and returns the bytes to
// send the caller now.
func (sg *sseGuard) feed(chunk []byte) []byte {
	if sg.stopped {
		return nil
	}
	if sg.bypass {
		return chunk
	}
	sg.buf = append(sg.buf, chunk...)
	var out []byte
	for !sg.stopped {
		end := eventEnd(sg.buf)
		if end < 0 {
			break
		}
		out = append(out, sg.process(sg.buf[:end])...)
		sg.buf = sg.buf[end:]
	}
	if !sg.stopped && len(sg.buf) > maxSSELineBytes {
		// An event this large cannot be held for scanning. Same choice as an
		// unparseable JSON reply: refuse under fail-closed, relay flagged
		// under fail-open.
		sg.unguardable = true
		if sg.failClosed {
			sg.stopped = true
			return append(out, sg.eg.refusal("response guard could not scan an oversized stream event and GATEWAY_FAIL_MODE=closed")...)
		}
		// What the guard was still holding belongs ahead of the bytes it is
		// about to stop reading; dropping it would cut a hole in the reply.
		for _, ev := range sg.finishEvents() {
			out = append(out, ev...)
		}
		if sg.stopped {
			return out
		}
		sg.bypass = true
		out = append(out, sg.buf...)
		sg.buf = nil
	}
	return out
}

// end is called when the vendor's stream finishes (or dies): it handles an
// unterminated last event and releases everything still held.
func (sg *sseGuard) end() []byte {
	if sg.stopped || sg.bypass {
		return nil
	}
	var out []byte
	if len(sg.buf) > 0 {
		out = sg.process(sg.buf)
		sg.buf = nil
	}
	if sg.stopped {
		return out
	}
	for _, ev := range sg.finishEvents() {
		out = append(out, ev...)
	}
	return out
}

// finishEvents flushes the held text, turning a block found at the very end
// into the refusal it has to be.
func (sg *sseGuard) finishEvents() [][]byte {
	evs := sg.eg.finish()
	if sg.g.blocked {
		sg.stopped = true
		return [][]byte{sg.eg.refusal(sg.g.blockMessage())}
	}
	if sg.g.action == actionDetect {
		return nil
	}
	return evs
}

// process handles one complete raw event (its lines and terminator).
func (sg *sseGuard) process(raw []byte) []byte {
	payload, ok := sseEventData(raw)
	if !ok {
		// Comment, keep-alive, or an event with no data. Sent at once even
		// while the guard is holding events behind a text block's tail: it
		// carries nothing a client orders by, and a keep-alive that waited
		// would not keep anything alive.
		return raw
	}
	if string(payload) == "[DONE]" {
		// OpenAI's terminator: anything still held goes out ahead of it.
		var out []byte
		for _, ev := range sg.finishEvents() {
			out = append(out, ev...)
		}
		if sg.stopped {
			return out
		}
		return append(out, raw...)
	}
	ev, ok := decodeObject(payload)
	if !ok {
		return raw // not a JSON object: nothing here is model text
	}
	before, changed := sg.eg.event(ev)
	if sg.g.blocked {
		sg.stopped = true
		return sg.eg.refusal(sg.g.blockMessage())
	}
	if sg.g.unscanned && !sg.unguardable {
		// Part of the reply is about to go out unscanned: the same choice
		// as an event too large to hold.
		sg.unguardable = true
		if sg.failClosed {
			sg.stopped = true
			return sg.eg.refusal("response guard could not scan a tool call's input larger than it holds and GATEWAY_FAIL_MODE=closed")
		}
	}
	if sg.g.action == actionDetect {
		return raw // monitoring: findings are reported, the stream is untouched
	}
	var out []byte
	for _, b := range before {
		out = append(out, b...)
	}
	this := raw
	if changed {
		if data, err := encodeObject(ev); err == nil {
			this = replaceEventData(raw, data)
		}
	}
	if sg.eg.hold(this) {
		return out
	}
	return append(out, this...)
}

// eventEnd returns the index just past the first complete SSE event in buf —
// its lines plus the blank line that terminates it — or -1 if none is complete.
func eventEnd(buf []byte) int {
	lineStart := 0
	for {
		i := bytes.IndexByte(buf[lineStart:], '\n')
		if i < 0 {
			return -1
		}
		line := bytes.TrimSuffix(buf[lineStart:lineStart+i], []byte("\r"))
		lineStart += i + 1
		if len(line) == 0 {
			return lineStart
		}
	}
}

// sseEventData joins an event's data lines (SSE allows several; both dialects
// send one). ok is false when the event carries no data line at all.
func sseEventData(raw []byte) (payload []byte, ok bool) {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		rest, isData := bytes.CutPrefix(line, []byte("data:"))
		if !isData {
			continue
		}
		rest = bytes.TrimPrefix(rest, []byte(" "))
		if ok {
			payload = append(payload, '\n')
		}
		payload = append(payload, rest...)
		ok = true
	}
	return bytes.TrimSpace(payload), ok
}

// replaceEventData rebuilds an event with its data replaced and every other
// line (event:, id:, retry:) kept as the vendor sent it.
func replaceEventData(raw, data []byte) []byte {
	var out []byte
	wrote := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			if !wrote {
				out = append(append(append(out, "data: "...), data...), '\n')
				wrote = true
			}
			continue
		}
		out = append(append(out, line...), '\n')
	}
	return append(out, '\n')
}

// relayGuardedStream is copyStreamWith for a guarded reply: same per-read
// flush, same usage tee (fed the vendor's own bytes, so token counts are
// unaffected by rewriting), with the guard between the two sockets.
func (s *Server) relayGuardedStream(w http.ResponseWriter, body io.Reader, d dialect, g *responseGuard, usage usageScanner, audit *RequestAudit) (tokensIn, tokensOut int64, err error) {
	sg := &sseGuard{g: g, eg: d.newEventGuard(g), failClosed: s.cfg.FailMode == "closed"}
	fl, canFlush := w.(http.Flusher)
	send := func(out []byte) error {
		if len(out) == 0 {
			return nil
		}
		if _, werr := w.Write(out); werr != nil {
			return werr
		}
		if canFlush {
			fl.Flush()
		}
		return nil
	}
	buf := make([]byte, 32<<10)
	for err == nil && !sg.stopped {
		n, rerr := body.Read(buf)
		if n > 0 {
			usage.feed(buf[:n])
			err = send(sg.feed(buf[:n]))
		}
		if rerr != nil {
			if err == nil {
				// The stream is over, cleanly or not: what was scanned and
				// held still belongs to the caller.
				err = send(sg.end())
			}
			if rerr != io.EOF && err == nil {
				err = rerr
			}
			break
		}
	}
	usage.flush()
	tokensIn, tokensOut = usage.totals()

	switch {
	case sg.unguardable:
		audit.ResponseGuard = model.ResponseUnguardable
		if sg.failClosed {
			audit.Error = model.GatewayErrResponseUnguardable
		}
	case g.runCut && !g.blocked:
		// Scanned, but not as one text: flagged, never refused (see runCut).
		// A reply the guard went on to refuse was not relayed at all, and its
		// report already says block.
		audit.ResponseGuard = model.ResponseUnguardable
	}
	g.fill(audit)
	return tokensIn, tokensOut, err
}

// anthropicEventGuard: text lives in content_block_delta events of type
// text_delta; a tool call's input in input_json_delta events.
//
// Deliberately not guarded, for the reason the request walk gives for the
// same field: thinking/signature deltas (server-signed).
//
// Citations are guarded: a citations_delta carries one whole citation whose
// cited_text quotes the source (see guardCitedText).
//
// All of a reply's text blocks share one channel (anthropicTextRun), because
// a client shows them as one text, citations split a reply into blocks
// mid-sentence, and a tool call can sit between "SSN 900-12-" and "3456". So
// a text block's stop does not release its tail: the tail waits for the next
// text block's text, and the stop — with every event after it, a whole tool
// call included — waits behind the tail. message_delta, message_stop or an
// error ends the run and releases everything.
//
// A tool call's input is a partial JSON document until its block stops, and
// masking a bare number inside a fragment would corrupt the call the caller
// is about to parse. So its input_json_delta events are held until the block
// stops; the joined input is then walked leaf by leaf as an unstreamed
// reply's is, and goes out as one input_json_delta in the first delta's place
// — masked if a value was found, as the vendor wrote it if not. Only the
// input is kept while it arrives, never the deltas' own framing, so what the
// cap counts is the input itself, however finely the vendor cut it.
//
// Whatever waits does so in one queue, in the vendor's order, so the caller
// still sees the vendor's events in the vendor's order. The queue and the
// tool inputs together are capped at maxHeldEventBytes: past it the run of
// text ends there, and a tool call whose input alone is past it goes out
// unscanned and makes the stream unguardable (sg.g.unscanned). A run ended
// while it still held text marks the reply too (sg.g.runCut): a value split
// across that point was scanned in two halves.
type anthropicEventGuard struct {
	g *responseGuard
	// cites counts the citations seen per content block, so a streamed
	// citation is reported under the same path the unstreamed reply uses.
	cites map[int]int
	// text marks the indexes of text blocks.
	text map[int]bool
	// queue is what waits to go out, oldest first. Its head goes out as soon
	// as it is ready; while anything waits, every later event waits too.
	queue []*waiting
	// tails maps a text field that has ended with its tail still held to its
	// place in the queue.
	tails map[*heldField]*waiting
	// tools are the tool calls whose input is still arriving, by block index;
	// unscanned the blocks whose input outgrew the cap and is relayed as it
	// comes.
	tools     map[int]*toolCall
	unscanned map[int]bool
	// take is the tool call the event just handled is input for. Set by
	// event, read by hold.
	take *toolCall
	// heldBytes is the size of the queued events plus the tool inputs still
	// being collected.
	heldBytes int
}

// waiting is one queue entry: an event, the place a tool call's input goes,
// or the place an ended text field's tail goes.
type waiting struct {
	ev   []byte
	tool *toolCall

	field *heldField
	text  string // the field's released text not yet sent
	done  bool   // every byte of the field has been released
}

// toolCall is one tool block's input, collected until the block stops.
type toolCall struct {
	index int
	input strings.Builder
	// ready: the block has stopped and its input was scanned (or given up
	// on); out is then the one delta that carries it. queued: the call has
	// its place in the queue (its first delta's).
	ready  bool
	out    []byte
	queued bool
}

func (a *anthropicEventGuard) event(ev map[string]any) (before [][]byte, changed bool) {
	if a.text == nil {
		a.text, a.tails = map[int]bool{}, map[*heldField]*waiting{}
		a.tools, a.unscanned = map[int]*toolCall{}, map[int]bool{}
	}
	a.take = nil
	var ended [][]byte
	if a.heldBytes > maxHeldEventBytes {
		// An event that ends the reply's content ends the run anyway: no cut.
		switch ev["type"] {
		case "message_delta", "message_stop", "error":
			ended = a.overflow(false)
		default:
			ended = a.overflow(true)
		}
	}
	defer func() { before = append(ended, before...) }()
	index := jsonInt(ev["index"])
	path := anthropicTextPath(index)
	switch ev["type"] {
	case "content_block_start":
		block, _ := ev["content_block"].(map[string]any)
		if block["type"] != "text" {
			// A tool call, thinking, a server tool's result: the text goes on
			// across it. Input that arrives whole here is scanned here.
			if in, ok := block["input"]; ok {
				if v, c := guardJSONLeaves(a.g, in, anthropicInputPath(index)); c {
					block["input"] = v
					changed = true
				}
			}
			break
		}
		a.text[index] = true
		cites, _ := block["citations"].([]any)
		for _, c := range cites {
			cm, _ := c.(map[string]any)
			changed = a.citation(index, cm) || changed
		}
		if text, ok := block["text"].(string); ok && text != "" {
			block["text"] = a.place(a.g.add(anthropicTextRun, path, index, text), path)
			changed = true
		}
	case "content_block_delta":
		delta, _ := ev["delta"].(map[string]any)
		switch text, ok := delta["text"].(string); {
		case ok && delta["type"] == "text_delta":
			a.text[index] = true
			delta["text"] = a.place(a.g.add(anthropicTextRun, path, index, text), path)
			changed = true
		case delta["type"] == "citations_delta":
			cm, _ := delta["citation"].(map[string]any)
			changed = a.citation(index, cm)
		case delta["type"] == "input_json_delta" && !a.unscanned[index]:
			part, _ := delta["partial_json"].(string)
			t := a.tools[index]
			if t == nil {
				t = &toolCall{index: index}
				a.tools[index] = t
			}
			t.input.WriteString(part)
			a.heldBytes += len(part)
			a.take = t
		}
	case "content_block_stop":
		if a.text[index] {
			a.place(a.g.end(anthropicTextRun, path), "")
		}
		if t := a.tools[index]; t != nil {
			a.closeTool(t)
		}
	case "message_delta", "message_stop", "error":
		// The reply's content is over. If the vendor skipped a block's stop —
		// or is ending the stream with an error of its own — what is held
		// still goes out first. A caller's SDK stops reading at the error.
		a.closeTools()
		a.place(a.g.flushPieces(anthropicTextRun), "")
	}
	return a.drain(), changed
}

// overflow is the cap. A vendor that keeps sending events and never the next
// text block's text cannot make the guard hold without limit: the run of text
// ends here, and what it held goes out before this event. A value split
// across this point is then scanned in two halves, so if the run still held
// text the reply is marked (runCut). If a tool call's input is still what
// holds the queue past the cap, that call goes out unscanned.
func (a *anthropicEventGuard) overflow(cuts bool) [][]byte {
	if ch, ok := a.g.channels[anthropicTextRun]; ok && cuts && ch.pending != "" {
		a.g.runCut = true
	}
	a.place(a.g.flushPieces(anthropicTextRun), "")
	out := a.drain()
	if a.heldBytes > maxHeldEventBytes {
		for index, t := range a.tools {
			raw := t.input.String()
			a.heldBytes -= len(raw)
			t.input.Reset()
			t.ready = true
			if t.queued {
				t.out = anthropicInputDelta(index, raw)
				a.heldBytes += len(t.out)
			}
			a.unscanned[index] = true
			delete(a.tools, index)
			a.g.unscanned = true
		}
		out = append(out, a.drain()...)
	}
	return out
}

// closeTool scans a tool call whose block has stopped.
func (a *anthropicEventGuard) closeTool(t *toolCall) {
	delete(a.tools, t.index)
	raw := t.input.String()
	a.heldBytes -= len(raw)
	t.input.Reset()
	t.ready = true
	out, changed := guardToolInputJSON(a.g, anthropicInputPath(t.index), raw)
	if !t.queued {
		return // detect: the vendor's deltas went out as they came
	}
	if !changed || a.g.action != actionMask {
		out = raw
	}
	t.out = anthropicInputDelta(t.index, out)
	a.heldBytes += len(t.out) // held until it reaches the head of the queue
}

func (a *anthropicEventGuard) closeTools() {
	for _, t := range a.tools {
		a.closeTool(t)
	}
}

// place routes released text. Text for the field the current event carries
// (ownPath) is returned, to go out in that event. Text for a field that has a
// place in the queue goes there. Any other text becomes a delta of its own at
// the back of the queue. Then every field that has ended with its tail still
// held gets its place, at the back.
func (a *anthropicEventGuard) place(ps []piece, ownPath string) (own string) {
	for _, p := range ps {
		switch w := a.tails[p.field]; {
		case w != nil:
			w.text += p.text
			w.done = p.done
		case p.path == ownPath && !p.done:
			own += p.text
		case p.text != "":
			a.push(&waiting{ev: anthropicTextDelta(p.index, p.text)})
		}
	}
	if ch, ok := a.g.channels[anthropicTextRun]; ok {
		for _, f := range ch.fields {
			if f.ended && a.tails[f] == nil {
				w := &waiting{field: f}
				a.tails[f] = w
				a.push(w)
			}
		}
	}
	return own
}

func (a *anthropicEventGuard) push(w *waiting) {
	a.queue = append(a.queue, w)
	a.heldBytes += len(w.ev)
}

// drain sends the head of the queue for as long as it is ready.
func (a *anthropicEventGuard) drain() [][]byte {
	var out [][]byte
	for len(a.queue) > 0 {
		w := a.queue[0]
		switch {
		case w.field != nil:
			if w.text != "" {
				out = append(out, anthropicTextDelta(w.field.index, w.text))
				w.text = ""
			}
			if !w.done {
				return out
			}
			delete(a.tails, w.field)
		case w.tool != nil:
			if !w.tool.ready {
				return out
			}
			out = append(out, w.tool.out)
			a.heldBytes -= len(w.tool.out)
			w.tool.out = nil
		default:
			out = append(out, w.ev)
		}
		a.heldBytes -= len(w.ev)
		a.queue[0] = nil
		a.queue = a.queue[1:]
	}
	return out
}

func (a *anthropicEventGuard) hold(ev []byte) bool {
	if t := a.take; t != nil {
		// Tool input waits for its block's stop even when nothing else is
		// waiting. The event itself is not kept: its input already is, and
		// the call goes out as one delta in the first one's place.
		a.take = nil
		if !t.queued {
			t.queued = true
			a.push(&waiting{tool: t})
		}
		return true
	}
	if len(a.queue) == 0 {
		return false
	}
	a.push(&waiting{ev: append([]byte(nil), ev...)})
	return true
}

func (a *anthropicEventGuard) citation(block int, cm map[string]any) bool {
	if a.cites == nil {
		a.cites = map[int]int{}
	}
	n := a.cites[block]
	a.cites[block] = n + 1
	return guardCitedText(a.g, block, n, cm)
}

func (a *anthropicEventGuard) finish() [][]byte {
	if a.text == nil {
		return nil // no event was ever handled
	}
	a.closeTools()
	a.place(a.g.flushPieces(anthropicTextRun), "")
	return a.drain()
}

func (a *anthropicEventGuard) refusal(msg string) []byte {
	data, _ := encodeObject(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": msg},
	})
	return sseEvent("error", data)
}

func anthropicTextDelta(index int, text string) []byte {
	data, _ := encodeObject(map[string]any{
		"type": "content_block_delta", "index": index,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
	return sseEvent("content_block_delta", data)
}

func anthropicInputDelta(index int, input string) []byte {
	data, _ := encodeObject(map[string]any{
		"type": "content_block_delta", "index": index,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": input},
	})
	return sseEvent("content_block_delta", data)
}

// openAIEventGuard: text lives in choices[].delta.content, one channel per
// choice index, flushed when that choice reports a finish_reason. A tool
// call's arguments live in choices[].delta.tool_calls[].function.arguments.
//
// Arguments are guarded as an Anthropic tool call's input is (see
// anthropicEventGuard), with the same machinery and the same cap. They are a
// partial JSON document until the call ends, which for OpenAI is the choice's
// finish_reason (or [DONE], a vendor error, the end of the stream). So the
// chunk that starts a call — its id and name — is held as the call's place,
// each later fragment is taken out of its chunk, and when the call ends the
// joined arguments are walked leaf by leaf, as an unstreamed reply's are, and
// go out whole in the first chunk: masked if a value was found, as the vendor
// wrote them if not. A chunk left with nothing but framing once its fragment
// is out is dropped, as Anthropic's input_json_delta events are, so the cap
// counts the arguments, not each fragment's framing. Framing is what a vendor
// puts on every chunk: the index, null or empty values (an empty content, an
// empty delta), a repeated role, Azure's content_filter_results /
// content_filter_offsets, and a call's id, type or function.name repeated
// unchanged (foldRepeats). A chunk that still carries anything else — text, a
// finish_reason, another call — waits whole, and counts.
//
// Arguments sent as a JSON object rather than a string (non-conforming
// vendors and proxies) are whole as they arrive, so they are walked leaf by
// leaf where they are, and stay an object in their own chunk. A call whose
// first chunk carried an object and whose later fragments are strings gets
// its joined strings as one more entry for the same call at the end of that
// chunk's tool_calls, so nothing the vendor sent is overwritten.
//
// While a call is held every later event waits behind it in one queue, in
// the vendor's order. Text the choice was still holding when its first call
// started has a place in the queue ahead of the call; text after it stays in
// the same channel, so a value is still joined across the call. The queue and
// the arguments together are capped at maxHeldEventBytes: past it every call
// still arriving goes out unscanned and makes the stream unguardable
// (sg.g.unscanned), and a run of text the cap ended while it still held text
// marks the reply (sg.g.runCut).
//
// Deliberately not guarded: the deprecated delta.function_call.arguments and
// reasoning / reasoning_content. logprobs are removed rather than relayed,
// because they restate the masked text.
type openAIEventGuard struct {
	g *responseGuard
	// envelope is the top-level fields of the last chunk seen (id, model,
	// created…), reused when the guard has to emit a chunk of its own.
	envelope map[string]any

	// queue is what waits to go out, oldest first; while anything waits,
	// every later event waits too. ready is what event and finish hand back.
	queue []*openAIWaiting
	ready [][]byte
	// tails maps a text field that ended when its choice's first tool call
	// started, its tail still held, to its place in the queue.
	tails map[*heldField]*openAIWaiting
	// calls are the tool calls whose arguments are still arriving, by
	// openAICallKey; unscanned the calls given up on at the cap, whose
	// fragments are relayed as they come.
	calls     map[string]*openAICall
	unscanned map[string]bool
	// take is the chunk the event just handled, when it starts a call: it is
	// held as that call's place. drop: the chunk carried nothing but argument
	// fragments, now kept with their call. Set by event, read by hold.
	take *openAIWaiting
	drop bool
	// heldBytes is the size of the queued events plus the arguments held.
	heldBytes int
}

// openAIWaiting is one queue entry: an event; a call's first chunk (doc set),
// sent re-encoded once its calls are ready; or the place an ended text
// field's tail goes.
type openAIWaiting struct {
	ev    []byte
	doc   map[string]any
	calls []*openAICall
	size  int

	field *heldField
	text  string
	done  bool
}

// openAICall is one tool call's arguments, collected until the call ends.
type openAICall struct {
	choice, index int
	// tc is the call's entry in its first chunk; ready writes the arguments
	// there. w is that chunk's place in the queue.
	tc    map[string]any
	w     *openAIWaiting
	input strings.Builder
	// delta is the call's choice delta in its first chunk. sawString: the
	// vendor sent this call at least one arguments string (rather than none,
	// or only a JSON object, which is scanned where it is).
	delta     map[string]any
	sawString bool
	ready     bool
	// seen is the last id, type and function.name the call carried, so a
	// fragment that repeats them unchanged can be folded (foldRepeats).
	seen map[string]string
	// counted is what this call adds to heldBytes now.
	counted int
}

func openAICallKey(choice, call int) string { return strconv.Itoa(choice) + "/" + strconv.Itoa(call) }

func (o *openAIEventGuard) init() {
	if o.calls == nil {
		o.calls, o.unscanned = map[string]*openAICall{}, map[string]bool{}
		o.tails = map[*heldField]*openAIWaiting{}
	}
}

func (o *openAIEventGuard) event(ev map[string]any) (before [][]byte, changed bool) {
	o.init()
	o.take, o.drop = nil, false
	choices, isChunk := ev["choices"].([]any)
	_, vendorError := ev["error"]
	if o.heldBytes > maxHeldEventBytes {
		// A chunk that ends its choice, or the vendor's error, ends the run of
		// text anyway: no cut.
		cuts := !vendorError
		for _, c := range choices {
			if cm, _ := c.(map[string]any); cm["finish_reason"] != nil {
				cuts = false
			}
		}
		o.overflow(cuts)
	}
	if !isChunk {
		if vendorError {
			return o.finish(), false // held text goes out ahead of the vendor's error
		}
		return o.flushReady(), false
	}
	o.envelope = map[string]any{}
	for k, v := range ev {
		if k != "choices" && k != "usage" {
			o.envelope[k] = v
		}
	}
	empty := len(choices) > 0 && ev["usage"] == nil
	stripped := false
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			empty = false
			continue
		}
		changed = dropLogprobs(cm) || changed
		index := jsonInt(cm["index"])
		path := openAITextPath(index)
		delta, _ := cm["delta"].(map[string]any)
		content, hasContent := delta["content"].(string)
		finished := cm["finish_reason"] != nil

		out := ""
		if hasContent && content != "" {
			out = o.place(o.g.add(path, path, index, content))
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			kept, s, started, masked := o.toolCalls(ev, delta, index, tcs)
			stripped = stripped || s
			changed = changed || s || masked || o.take != nil
			if len(kept) == 0 {
				delete(delta, "tool_calls")
			} else {
				delta["tool_calls"] = kept
			}
			if started && o.g.action != actionDetect {
				// The choice's first call: the text before it goes out ahead
				// of it — what is released now in a chunk of ours (this one
				// is the call's place, and waits), the held tail in a place
				// of its own in the queue.
				pre := out + o.place(o.g.end(path, path))
				out = ""
				if pre != "" {
					o.emit(o.chunk(index, pre))
				}
				o.tailFields(path)
			}
		}
		if finished {
			out += o.place(o.g.flushPieces(path))
			o.closeCalls(index)
		}
		switch {
		case hasContent && (content != "" || out != ""):
			delta["content"] = out
			changed = true
		case out != "":
			// A finish chunk with no content field of its own: the held text
			// goes out in a chunk of ours, ahead of it.
			o.emit(o.chunk(index, out))
		}
		if !emptyChoice(cm) {
			empty = false
		}
	}
	o.drop = empty && stripped && o.take == nil
	return o.flushReady(), changed
}

// flushReady sends what is ready and hands it back.
func (o *openAIEventGuard) flushReady() [][]byte {
	o.drain()
	out := o.ready
	o.ready = nil
	return out
}

// toolCalls handles one choice's delta.tool_calls: a call seen for the first
// time makes this chunk its place (o.take); a later fragment's arguments are
// taken out and kept with the call. It returns the entries left, whether any
// arguments were taken out, whether this is the choice's first call, and
// whether arguments sent as an object were masked in place.
func (o *openAIEventGuard) toolCalls(ev, delta map[string]any, choice int, tcs []any) (kept []any, stripped, started, masked bool) {
	first := true
	for _, c := range o.calls {
		first = first && c.choice != choice
	}
	for key := range o.unscanned {
		first = first && !strings.HasPrefix(key, strconv.Itoa(choice)+"/")
	}
	for j, x := range tcs {
		tc, ok := x.(map[string]any)
		if !ok {
			kept = append(kept, x)
			continue
		}
		n := j
		if _, has := tc["index"]; has {
			n = jsonInt(tc["index"])
		}
		key := openAICallKey(choice, n)
		fn, _ := tc["function"].(map[string]any)
		args, hasArgs := fn["arguments"].(string)
		if v := fn["arguments"]; v != nil && !hasArgs {
			// Arguments sent as a JSON object: whole already, so walked here
			// and left where they are, in the shape they came in.
			if nv, diff := guardJSONLeaves(o.g, v, openAIArgumentsPath(choice, n)); diff && o.g.action == actionMask {
				fn["arguments"] = nv
				masked = true
			}
		}
		if o.unscanned[key] {
			kept = append(kept, tc)
			continue
		}
		call := o.calls[key]
		if call == nil {
			started = started || first
			if o.take == nil {
				o.take = &openAIWaiting{doc: ev}
			}
			call = &openAICall{choice: choice, index: n, tc: tc, w: o.take, delta: delta, sawString: hasArgs}
			call.seen = map[string]string{}
			call.foldRepeats(tc, fn) // records the first chunk's values; nothing to fold yet
			o.calls[key] = call
			o.take.calls = append(o.take.calls, call)
			call.input.WriteString(args)
			call.counted = len(args)
			o.heldBytes += len(args)
			kept = append(kept, tc)
			continue
		}
		took := false
		if hasArgs {
			call.sawString = true
			call.input.WriteString(args)
			call.counted += len(args)
			o.heldBytes += len(args)
			delete(fn, "arguments")
			took = true
		}
		if call.foldRepeats(tc, fn) {
			took = true
		}
		if took {
			stripped = true
			if fn != nil && len(fn) == 0 {
				delete(tc, "function")
			}
		}
		if !onlyIndex(tc) {
			kept = append(kept, tc)
		}
	}
	return kept, stripped, started, masked
}

// foldRepeats takes out of a later fragment of a call the id, type and
// function.name values that repeat, unchanged, the last ones the call carried
// (some vendors put them on every fragment). They carry nothing new, so like
// the fragment's arguments they are not held or counted, and a chunk left
// with nothing else is dropped. A value that differs is not a repeat: it
// stays where the vendor put it, and is what later fragments are compared
// with. Only string values are folded. On the call's first chunk it just
// records the values. It reports whether it took anything out.
func (c *openAICall) foldRepeats(tc, fn map[string]any) (took bool) {
	fold := func(m map[string]any, field, key string) {
		v, ok := m[field].(string)
		if !ok {
			return
		}
		if last, seen := c.seen[key]; seen && last == v {
			delete(m, field)
			took = true
			return
		}
		c.seen[key] = v
	}
	fold(tc, "id", "id")
	fold(tc, "type", "type")
	if fn != nil {
		fold(fn, "name", "name")
	}
	return took
}

// tailFields gives every field of the channel at path that has ended with its
// tail still held a place at the back of the queue. The channel stays open,
// so text after a call is still scanned joined to the text before it.
func (o *openAIEventGuard) tailFields(path string) {
	if ch, ok := o.g.channels[path]; ok {
		for _, f := range ch.fields {
			if f.ended && o.tails[f] == nil {
				w := &openAIWaiting{field: f}
				o.tails[f] = w
				o.queue = append(o.queue, w)
			}
		}
	}
}

// place routes released text: text of a field with a place in the queue goes
// there; the rest is returned, to go out with the current event.
func (o *openAIEventGuard) place(ps []piece) (own string) {
	for _, p := range ps {
		if w := o.tails[p.field]; w != nil {
			w.text += p.text
			w.done = p.done
			continue
		}
		own += p.text
	}
	return own
}

// emit sends a chunk of the guard's own: now, or behind what is waiting.
func (o *openAIEventGuard) emit(b []byte) {
	if len(o.queue) > 0 {
		o.push(&openAIWaiting{ev: b})
		return
	}
	o.ready = append(o.ready, b)
}

func (o *openAIEventGuard) push(w *openAIWaiting) {
	if w.doc == nil {
		w.size = len(w.ev)
	}
	o.queue = append(o.queue, w)
	o.heldBytes += w.size
}

// closeCalls ends the calls of one choice (choice < 0: every call), scanning
// their arguments.
func (o *openAIEventGuard) closeCalls(choice int) {
	keys := make([]string, 0, len(o.calls))
	for key, c := range o.calls {
		if choice < 0 || c.choice == choice {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		o.closeCall(key, true)
	}
}

// closeCall ends one call. scan: its joined arguments are scanned, and masked
// when masking; otherwise (the cap) they go out as sent and the stream is
// unguardable. Either way they are written into the call's first chunk.
func (o *openAIEventGuard) closeCall(key string, scan bool) {
	c := o.calls[key]
	delete(o.calls, key)
	raw := c.input.String()
	c.input.Reset()
	o.heldBytes -= c.counted
	c.counted = 0
	out := raw
	if !scan {
		o.unscanned[key] = true
		o.g.unscanned = true
	} else if c.sawString {
		if masked, diff := guardToolInputJSON(o.g, openAIArgumentsPath(c.choice, c.index), raw); diff && o.g.action == actionMask {
			out = masked
		}
	}
	c.ready = true
	if !c.sawString {
		// No arguments string came: the call's arguments were absent, or an
		// object already scanned where it is. Nothing to write.
		return
	}
	fn, _ := c.tc["function"].(map[string]any)
	switch v := fn["arguments"]; v.(type) {
	case nil, string:
		if fn == nil {
			fn = map[string]any{}
			c.tc["function"] = fn
		}
		fn["arguments"] = out
	default:
		// The first chunk carried an object, the strings came later: they go
		// out as one more entry for the call, so the object is not overwritten.
		if out == "" {
			return
		}
		list, _ := c.delta["tool_calls"].([]any)
		c.delta["tool_calls"] = append(list, map[string]any{"index": c.index, "function": map[string]any{"arguments": out}})
	}
	if c.w.size > 0 { // its chunk is queued: held until it reaches the head
		c.counted = len(out)
		c.w.size += c.counted
		o.heldBytes += c.counted
	}
}

// overflow is the cap: every call still arriving goes out unscanned, and a
// run of text holding the queue ends here (marked, if it held text and cuts).
func (o *openAIEventGuard) overflow(cuts bool) {
	keys := make([]string, 0, len(o.calls))
	for key := range o.calls {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		o.closeCall(key, false)
	}
	o.drain()
	if len(o.queue) == 0 {
		return
	}
	for _, key := range o.g.open() {
		ch := o.g.channels[key]
		tailed := false
		for _, f := range ch.fields {
			tailed = tailed || o.tails[f] != nil
		}
		if !tailed {
			continue
		}
		if cuts && ch.pending != "" {
			o.g.runCut = true
		}
		for _, p := range o.g.flushPieces(key) {
			if w := o.tails[p.field]; w != nil {
				w.text += p.text
				w.done = p.done
			} else if p.text != "" {
				o.emit(o.chunk(p.index, p.text))
			}
		}
	}
	o.drain()
}

// drain moves the head of the queue to ready for as long as it is ready.
func (o *openAIEventGuard) drain() {
	for len(o.queue) > 0 {
		w := o.queue[0]
		switch {
		case w.field != nil:
			if w.text != "" {
				o.ready = append(o.ready, o.chunk(w.field.index, w.text))
				w.text = ""
			}
			if !w.done {
				return
			}
			delete(o.tails, w.field)
		case w.doc != nil:
			for _, c := range w.calls {
				if !c.ready {
					return
				}
				c.counted = 0
			}
			ev := w.ev
			if data, err := encodeObject(w.doc); err == nil {
				ev = replaceEventData(w.ev, data)
			}
			o.ready = append(o.ready, ev)
		default:
			o.ready = append(o.ready, w.ev)
		}
		o.heldBytes -= w.size
		o.queue[0] = nil
		o.queue = o.queue[1:]
	}
}

func (o *openAIEventGuard) hold(ev []byte) bool {
	if o.drop {
		o.drop = false
		return true
	}
	if w := o.take; w != nil {
		o.take = nil
		ready := true
		for _, c := range w.calls {
			ready = ready && c.ready
		}
		if ready && len(o.queue) == 0 {
			return false // the call ended in its own first chunk
		}
		w.ev = append([]byte(nil), ev...)
		w.size = len(w.ev)
		for _, c := range w.calls {
			if c.ready {
				if fn, ok := c.tc["function"].(map[string]any); ok {
					a, _ := fn["arguments"].(string)
					c.counted = len(a)
					w.size += c.counted
				}
			}
		}
		o.push(w)
		return true
	}
	if len(o.queue) == 0 {
		return false
	}
	o.push(&openAIWaiting{ev: append([]byte(nil), ev...)})
	return true
}

func (o *openAIEventGuard) finish() [][]byte {
	o.init()
	o.closeCalls(-1)
	for _, key := range o.g.open() {
		for _, p := range o.g.flushPieces(key) {
			if w := o.tails[p.field]; w != nil {
				w.text += p.text
				w.done = p.done
			} else if p.text != "" {
				o.emit(o.chunk(p.index, p.text))
			}
		}
	}
	return o.flushReady()
}

// emptyChoice reports whether a stream choice, its argument fragments taken
// out, carries nothing but framing: no finish reason, no logprobs, a delta
// with no value in it but empty ones and a role, and per-chunk annotations a
// vendor puts on every chunk (Azure's content_filter_results / _offsets).
func emptyChoice(cm map[string]any) bool {
	for k, v := range cm {
		switch {
		case k == "finish_reason":
			if v != nil {
				return false
			}
		case k == "index", k == "content_filter_results", k == "content_filter_offsets", vacuous(v):
		case k == "delta":
			d, ok := v.(map[string]any)
			if !ok {
				return false
			}
			for dk, dv := range d {
				if _, isRole := dv.(string); !(dk == "role" && isRole) && !vacuous(dv) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// vacuous reports whether a JSON value is null or empty ("", {}, []).
func vacuous(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

// onlyIndex reports whether a delta tool call has nothing left but its index.
func onlyIndex(tc map[string]any) bool {
	for k, v := range tc {
		if k != "index" && v != nil {
			return false
		}
	}
	return true
}

func (o *openAIEventGuard) chunk(index int, text string) []byte {
	ev := map[string]any{}
	for k, v := range o.envelope {
		ev[k] = v
	}
	ev["choices"] = []any{map[string]any{
		"index": index, "delta": map[string]any{"content": text}, "finish_reason": nil,
	}}
	data, _ := encodeObject(ev)
	return sseEvent("", data)
}

func (o *openAIEventGuard) refusal(msg string) []byte {
	data, _ := encodeObject(map[string]any{
		"error": map[string]any{"message": msg, "type": "api_error", "param": nil, "code": "response_blocked"},
	})
	return append(sseEvent("", data), "data: [DONE]\n\n"...)
}

// sseEvent frames one event. name is omitted when empty (OpenAI sends bare
// data lines; Anthropic names every event).
func sseEvent(name string, data []byte) []byte {
	var out []byte
	if name != "" {
		out = append(append(append(out, "event: "...), name...), '\n')
	}
	out = append(append(out, "data: "...), data...)
	return append(out, "\n\n"...)
}

// ---- JSON helpers ----

// decodeObject parses a JSON object keeping numbers as written, so re-encoding
// an event the guard touched cannot turn a large id or timestamp into a float.
func decodeObject(b []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// decodeValue parses exactly one JSON value of any kind, numbers kept as
// written. Trailing data makes it fail: re-encoding would silently drop it.
func decodeValue(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// encodeObject is json.Marshal without HTML escaping: model text is full of
// <, > and &, and there is no reason for the guard to rewrite them.
func encodeObject(m map[string]any) ([]byte, error) { return encodeValue(m) }

func encodeValue(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func jsonInt(v any) int {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}
