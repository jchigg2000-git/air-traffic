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

// responseGuard is one request's response-side filter: the text channels of
// the reply (one per content block / choice), and what was found in them.
type responseGuard struct {
	chain    *detect.Chain
	action   string // mask | block | detect
	holdback int

	channels   map[string]*textChannel
	redactions []Redaction
	scanTime   time.Duration
	// blocked is set when action is block and a detection became releasable.
	// From then on nothing more is released.
	blocked bool
}

// textChannel is one reassembled text field of the reply.
type textChannel struct {
	path  string
	index int
	// ctx is a tail of the ORIGINAL text already released (never the masked
	// form — the detector must see what the vendor sent), starting at a point
	// where a fresh scan agrees with a scan of the whole field (syncPoint).
	// pending is received and not yet released. released counts original
	// bytes sent so far, which is what turns a window offset into an offset
	// into the whole field.
	ctx      string
	pending  string
	released int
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

// push adds streamed text to a channel and returns what may be sent now.
func (g *responseGuard) push(path string, index int, delta string) string {
	ch, ok := g.channels[path]
	if !ok {
		ch = &textChannel{path: path, index: index}
		g.channels[path] = ch
	}
	ch.pending += delta
	return g.release(ch, false)
}

// flush ends a channel and returns everything it was still holding.
func (g *responseGuard) flush(path string) string {
	ch, ok := g.channels[path]
	if !ok {
		return ""
	}
	delete(g.channels, path)
	return g.release(ch, true)
}

// whole scans a complete text field (an unstreamed reply) in one pass.
func (g *responseGuard) whole(path string, text string) string {
	return g.release(&textChannel{path: path, pending: text}, true)
}

// open lists the channels still holding text, in a stable order.
func (g *responseGuard) open() []*textChannel {
	out := make([]*textChannel, 0, len(g.channels))
	for _, ch := range g.channels {
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].index < out[j].index })
	return out
}

// release scans the channel's window and returns the text that is safe to
// send: everything up to the holdback, never cutting through a detected span.
// final releases the lot — the field is complete, so nothing can still arrive
// to extend or overrule a match.
func (g *responseGuard) release(ch *textChannel, final bool) string {
	if g.blocked {
		return ""
	}
	base := len(ch.ctx)
	window := ch.ctx + ch.pending
	cut := len(window)
	if !final {
		cut -= g.holdback
	}
	if cut <= base {
		return "" // nothing has aged out of the holdback yet
	}

	started := time.Now()
	spans, raw := g.chain.ScanLocal(window)
	g.scanTime += time.Since(started)

	if !final {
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
		if cut <= base {
			return ""
		}
	}

	var apply []detect.Span
	for _, sp := range spans {
		if sp.End <= base || sp.Start >= cut || sp.End > cut {
			continue // already released, or still held
		}
		// A match that began in already-released text is a value longer than
		// the holdback: its head is gone. Mask and report what is left.
		start := max(sp.Start, base)
		g.redactions = append(g.redactions, Redaction{
			Path: ch.path, Type: sp.Type,
			Start: ch.released + start - base, End: ch.released + sp.End - base,
			Detector: sp.Detector, Confidence: sp.Confidence,
		})
		apply = append(apply, detect.Span{Start: start - base, End: sp.End - base, Type: sp.Type})
	}
	if len(apply) > 0 && g.action == actionBlock {
		g.blocked = true
		return ""
	}

	out := window[base:cut]
	ch.released += len(out)
	ch.ctx = window[syncPoint(window, raw, cut, g.holdback*maxHoldFactor):cut]
	ch.pending = window[cut:]
	if g.action == actionMask {
		out = redact.Mask(out, apply)
	}
	return out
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

func anthropicGuardJSON(g *responseGuard, doc map[string]any) (changed bool) {
	blocks, _ := doc["content"].([]any)
	for i, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok || bm["type"] != "text" {
			continue
		}
		if text, ok := bm["text"].(string); ok {
			if out := g.whole(anthropicTextPath(i), text); out != text {
				bm["text"] = out
				changed = true
			}
		}
		cites, _ := bm["citations"].([]any)
		for j, c := range cites {
			cm, _ := c.(map[string]any)
			changed = guardCitedText(g, i, j, cm) || changed
		}
	}
	return changed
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
		text, ok := msg["content"].(string)
		if !ok {
			continue
		}
		if out := g.whole(openAITextPath(jsonInt(cm["index"])), text); out != text {
			msg["content"] = out
			changed = true
		}
	}
	return changed
}

// The path a response redaction is reported under. A streamed reply and an
// unstreamed one name the same field the same way, so a consumer of the
// report never needs to know which it was.
func anthropicTextPath(index int) string { return fmt.Sprintf("content[%d].text", index) }
func anthropicCitationPath(block, n int) string {
	return fmt.Sprintf("content[%d].citations[%d].cited_text", block, n)
}
func openAITextPath(index int) string { return fmt.Sprintf("choices[%d].message.content", index) }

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
		return raw // comment, keep-alive, or an event with no data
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
	if sg.g.action == actionDetect {
		return raw // monitoring: findings are reported, the stream is untouched
	}
	var out []byte
	for _, b := range before {
		out = append(out, b...)
	}
	if !changed {
		return append(out, raw...)
	}
	data, err := encodeObject(ev)
	if err != nil {
		return append(out, raw...)
	}
	return append(out, replaceEventData(raw, data)...)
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

	if sg.unguardable {
		audit.ResponseGuard = model.ResponseUnguardable
		if sg.failClosed {
			audit.Error = model.GatewayErrResponseUnguardable
		}
	}
	g.fill(audit)
	return tokensIn, tokensOut, err
}

// anthropicEventGuard: text lives in content_block_delta events of type
// text_delta, one channel per content block index.
//
// Deliberately not guarded, for the reasons the request walk gives for the
// same fields: thinking/signature deltas (server-signed) and input_json_delta
// (a partial JSON document — masking a bare number inside it would corrupt
// the tool call the caller is about to parse).
//
// Citations are guarded: a citations_delta carries one whole citation whose
// cited_text quotes the source (see guardCitedText).
type anthropicEventGuard struct {
	g *responseGuard
	// cites counts the citations seen per content block, so a streamed
	// citation is reported under the same path the unstreamed reply uses.
	cites map[int]int
}

func (a *anthropicEventGuard) event(ev map[string]any) (before [][]byte, changed bool) {
	index := jsonInt(ev["index"])
	path := anthropicTextPath(index)
	switch ev["type"] {
	case "content_block_start":
		block, _ := ev["content_block"].(map[string]any)
		if block["type"] != "text" {
			break
		}
		cites, _ := block["citations"].([]any)
		for _, c := range cites {
			cm, _ := c.(map[string]any)
			changed = a.citation(index, cm) || changed
		}
		if text, ok := block["text"].(string); ok && text != "" {
			block["text"] = a.g.push(path, index, text)
			changed = true
		}
		return nil, changed
	case "content_block_delta":
		delta, _ := ev["delta"].(map[string]any)
		if text, ok := delta["text"].(string); ok && delta["type"] == "text_delta" {
			delta["text"] = a.g.push(path, index, text)
			return nil, true
		}
		if delta["type"] == "citations_delta" {
			cm, _ := delta["citation"].(map[string]any)
			return nil, a.citation(index, cm)
		}
	case "content_block_stop":
		if rest := a.g.flush(path); rest != "" {
			return [][]byte{anthropicTextDelta(index, rest)}, false
		}
	case "message_stop", "error":
		// Every block should already have stopped; if the vendor skipped one
		// — or is ending the stream with an error of its own — the held text
		// still goes out first. A caller's SDK stops reading at the error.
		return a.finish(), false
	}
	return nil, false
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
	var out [][]byte
	for _, ch := range a.g.open() {
		if rest := a.g.flush(ch.path); rest != "" {
			out = append(out, anthropicTextDelta(ch.index, rest))
		}
	}
	return out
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

// openAIEventGuard: text lives in choices[].delta.content, one channel per
// choice index, flushed when that choice reports a finish_reason.
//
// Deliberately not guarded: tool_calls[].function.arguments (partial JSON, as
// above) and reasoning / reasoning_content. logprobs are removed rather than
// relayed, because they restate the masked text.
type openAIEventGuard struct {
	g *responseGuard
	// envelope is the top-level fields of the last chunk seen (id, model,
	// created…), reused when the guard has to emit a chunk of its own.
	envelope map[string]any
}

func (o *openAIEventGuard) event(ev map[string]any) (before [][]byte, changed bool) {
	choices, isChunk := ev["choices"].([]any)
	if !isChunk {
		if _, vendorError := ev["error"]; vendorError {
			return o.finish(), false // held text goes out ahead of the vendor's error
		}
		return nil, false
	}
	o.envelope = map[string]any{}
	for k, v := range ev {
		if k != "choices" && k != "usage" {
			o.envelope[k] = v
		}
	}
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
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
			out = o.g.push(path, index, content)
		}
		if finished {
			out += o.g.flush(path)
		}
		switch {
		case hasContent && (content != "" || out != ""):
			delta["content"] = out
			changed = true
		case out != "":
			// A finish chunk with no content field of its own: the held text
			// goes out in a chunk of ours, ahead of it.
			before = append(before, o.chunk(index, out))
		}
	}
	return before, changed
}

func (o *openAIEventGuard) finish() [][]byte {
	var out [][]byte
	for _, ch := range o.g.open() {
		if rest := o.g.flush(ch.path); rest != "" {
			out = append(out, o.chunk(ch.index, rest))
		}
	}
	return out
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

// encodeObject is json.Marshal without HTML escaping: model text is full of
// <, > and &, and there is no reason for the guard to rewrite them.
func encodeObject(m map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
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
