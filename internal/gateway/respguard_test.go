package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jchigg2000-git/air-traffic/internal/gateway/detect"
	"github.com/jchigg2000-git/air-traffic/internal/gateway/redact"
	"github.com/jchigg2000-git/air-traffic/internal/model"
)

// A reply that volunteers values the prompt never held, plus the order-number
// lookalike that must survive. Synthetic by construction.
const (
	leakText = "Here is the record on file. SSN 900-12-3456, card 4111 1111 1111 1111, " +
		"email dana.reyes@example.org, phone 415-555-0132. " +
		"Reference order ORD-123-45-6789 when you call."
	leakTrap = "ORD-123-45-6789"
)

var leakValues = []string{"900-12-3456", "4111 1111 1111 1111", "dana.reyes@example.org", "415-555-0132"}

// wholeTextMask is the reference answer: the same detectors run once over the
// complete reply. The stream guard must reproduce it exactly, whatever the
// chunking — that equality is what "the window does not change the verdict"
// means.
func wholeTextMask(text string) string {
	chain := &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}}
	return redact.Mask(text, chain.RunLocal(text))
}

// anthropicSSE renders text as an Anthropic stream cut every chunk bytes.
func anthropicSSE(text string, chunk int) string {
	var b strings.Builder
	ev := func(name string, payload any) {
		data, _ := json.Marshal(payload)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", name, data)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_1", "usage": map[string]int{"input_tokens": 41, "output_tokens": 0}}})
	ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""}})
	for i := 0; i < len(text); i += chunk {
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text[i:min(i+chunk, len(text))]}})
	}
	ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	ev("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 17}})
	ev("message_stop", map[string]any{"type": "message_stop"})
	return b.String()
}

// sseUpstream serves body as an event stream, one flush per event.
func sseUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, ev := range strings.SplitAfter(body, "\n\n") {
			_, _ = io.WriteString(w, ev)
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// anthropicStreamText reassembles what a client would display, and returns the
// event types in order. It fails on any event that is not well-formed.
func anthropicStreamText(t *testing.T, raw string) (text string, types []string) {
	t.Helper()
	for _, ev := range strings.Split(raw, "\n\n") {
		if strings.TrimSpace(ev) == "" {
			continue
		}
		var data string
		for _, line := range strings.Split(ev, "\n") {
			if rest, ok := strings.CutPrefix(line, "data: "); ok {
				data = rest
			}
		}
		var parsed struct {
			Type  string `json:"type"`
			Delta struct {
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			t.Fatalf("malformed event %q: %v", ev, err)
		}
		types = append(types, parsed.Type)
		if parsed.Type == "content_block_delta" {
			text += parsed.Delta.Text
		}
	}
	return text, types
}

func guardedGateway(t *testing.T, upstreamURL, action string, log *slog.Logger) *Server {
	t.Helper()
	t.Setenv("GATEWAY_RESPONSE_GUARD", "on")
	t.Setenv("GATEWAY_REDACT_ACTION", action)
	return newTestGatewayServer(t, upstreamURL, log)
}

const cleanStreamRequest = `{"model":"claude-test","stream":true,"messages":[{"role":"user","content":"look up the customer"}]}`

// The regression test for the feature. A value the model produced is split
// across SSE deltas so that no single event contains it; with the guard off it
// reaches the caller, with the guard on it never does — and the masked stream
// is exactly what a scan of the whole reply would have produced.
func TestResponseGuardMasksValuesSplitAcrossStreamDeltas(t *testing.T) {
	want := wholeTextMask(leakText)
	for _, v := range leakValues {
		if strings.Contains(want, v) {
			t.Fatalf("reference mask still contains %q; the fixture no longer exercises the detector", v)
		}
	}

	for _, chunk := range []int{1, 3, 5, 7, 48, 400} {
		t.Run(fmt.Sprintf("delta=%dB", chunk), func(t *testing.T) {
			upstream := sseUpstream(t, anthropicSSE(leakText, chunk))

			// Control: the same reply through a gateway without the guard.
			open := httptest.NewServer(newTestGatewayServer(t, upstream.URL, discardLogger()).Routes())
			defer open.Close()
			resp := postMessages(t, open.URL, cleanStreamRequest)
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if leaked, _ := anthropicStreamText(t, string(raw)); leaked != leakText {
				t.Fatalf("unguarded gateway altered the stream: %q", leaked)
			}

			var logs bytes.Buffer
			gw := guardedGateway(t, upstream.URL, "mask", slog.New(slog.NewJSONHandler(&logs, nil)))
			guarded := httptest.NewServer(gw.Routes())
			defer guarded.Close()
			resp = postMessages(t, guarded.URL, cleanStreamRequest)
			raw, _ = io.ReadAll(resp.Body)
			resp.Body.Close()

			got, types := anthropicStreamText(t, string(raw))
			for _, v := range leakValues {
				if strings.Contains(string(raw), v) || strings.Contains(got, v) {
					t.Errorf("planted value %q reached the caller", v)
				}
			}
			if got != want {
				t.Errorf("streamed mask differs from the whole-text mask\n got: %q\nwant: %q", got, want)
			}
			if !strings.Contains(got, leakTrap) {
				t.Errorf("order-number lookalike %s was altered: %q", leakTrap, got)
			}
			if types[0] != "message_start" || types[len(types)-1] != "message_stop" ||
				types[len(types)-2] != "message_delta" || types[len(types)-3] != "content_block_stop" {
				t.Errorf("event framing changed: %v", types)
			}

			audits := gw.audits.drain()
			if len(audits) != 1 {
				t.Fatalf("want 1 report, got %d", len(audits))
			}
			a := audits[0]
			if a.Action != actionPass || a.ResponseGuard != model.ResponseScanned || a.ResponseAction != actionMask {
				t.Errorf("report = action %q, response_guard %q, response_action %q", a.Action, a.ResponseGuard, a.ResponseAction)
			}
			if len(a.Redactions) != 0 {
				t.Errorf("response detections were filed as request redactions: %+v", a.Redactions)
			}
			if a.TokensIn != 41 || a.TokensOut != 17 {
				t.Errorf("usage through the guard = (%d, %d), want (41, 17)", a.TokensIn, a.TokensOut)
			}
			// Offsets are into the reply as the vendor sent it, so they locate
			// each planted value exactly — without the report ever holding one.
			var located []string
			for _, r := range a.ResponseRedactions {
				if r.Path != "content[0].text" {
					t.Errorf("redaction path = %q", r.Path)
				}
				located = append(located, leakText[r.Start:r.End])
			}
			if strings.Join(located, "|") != strings.Join(leakValues, "|") {
				t.Errorf("response redactions locate %q, want %q", located, leakValues)
			}
			report, _ := json.Marshal(a)
			for _, v := range leakValues {
				if strings.Contains(logs.String(), v) || strings.Contains(string(report), v) {
					t.Errorf("planted value %q reached a log line or the report", v)
				}
			}
		})
	}
}

// The window must reach the same verdict as a scan of the whole text when the
// evidence that settles it arrives late or was released early.
func TestResponseGuardWindowAgreesWithWholeText(t *testing.T) {
	filler := strings.Repeat("Nothing sensitive in this sentence at all. ", 4)
	cases := map[string]string{
		// A complete SSN at the tail, overruled by the hyphen that follows it.
		"overruled by what follows": filler + "Ticket 123-45-6789-0042 is closed. " + filler,
		// The "ORD-" that disqualifies the match is released before the
		// digits are scanned again: only the kept left context remembers it.
		"overruled by what was released": filler + "Reference ORD-123-45-6789 for the refund. " + filler,
		"value at the very end":          filler + "Reach her at dana.reyes@example.org",
		"value at the very start":        "900-12-3456 is the number on file. " + filler,
		"multibyte text around a value":  "Résumé reçu — «900-12-3456» — très bien, merci beaucoup à tous. " + filler,
		"back to back values":            filler + "900-12-3456 415-555-0132 dana.reyes@example.org " + filler,
		// Card after card with one space between: a scan that starts a group
		// into the run pairs the groups up differently, every pairing fails
		// Luhn, and the next card's first digits would be released. The kept
		// context has to start where the two scans agree.
		"a run of adjacent values": strings.Repeat("4111 1111 1111 1111 5500 0000 0000 0004 ", 8) + filler,
		// No whitespace anywhere: the context has to find its footing on
		// punctuation.
		"values packed in JSON": strings.Repeat(`{"ssn":"900-12-3456","card":"4111111111111111","ip":"10.20.30.40"},`, 6),
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			want := wholeTextMask(text)
			for _, chunk := range []int{1, 2, 3, 5, 13, 64, 65} {
				g := &responseGuard{
					chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
					action: actionMask, holdback: 64, channels: map[string]*textChannel{},
				}
				var got strings.Builder
				for i := 0; i < len(text); i += chunk {
					got.WriteString(g.push("content[0].text", 0, text[i:min(i+chunk, len(text))]))
				}
				got.WriteString(g.flush("content[0].text"))
				if got.String() != want {
					t.Errorf("delta=%dB\n got: %q\nwant: %q", chunk, got.String(), want)
				}
			}
		})
	}
}

// Under block the stream is cut before the value goes out, with an error the
// caller's SDK can parse.
func TestResponseGuardBlockCutsTheStream(t *testing.T) {
	upstream := sseUpstream(t, anthropicSSE(leakText, 5))
	gw := guardedGateway(t, upstream.URL, "block", discardLogger())
	srv := httptest.NewServer(gw.Routes())
	defer srv.Close()

	resp := postMessages(t, srv.URL, cleanStreamRequest)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	for _, v := range leakValues {
		if strings.Contains(string(raw), v) {
			t.Errorf("planted value %q reached the caller before the cut", v)
		}
	}
	text, types := anthropicStreamText(t, string(raw))
	if types[len(types)-1] != "error" {
		t.Fatalf("stream did not end in an error event: %v", types)
	}
	if !strings.Contains(string(raw), "event: error\n") || !strings.Contains(string(raw), "response blocked by gateway policy: detected SSN×1") {
		t.Errorf("missing the in-band refusal: %q", raw)
	}
	if !strings.HasPrefix(leakText, text) || strings.Contains(text, "SSN 9") {
		t.Errorf("text delivered before the cut = %q", text)
	}
	a := gw.audits.drain()[0]
	if a.ResponseAction != actionBlock || len(a.ResponseRedactions) != 1 || a.ResponseRedactions[0].Type != "SSN" {
		t.Errorf("report = %+v", a)
	}
}

func TestResponseGuardUnstreamedReply(t *testing.T) {
	reply := func(text string) string {
		b, _ := json.Marshal(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant",
			"content": []map[string]any{{"type": "text", "text": text}},
			"usage":   map[string]int{"input_tokens": 12, "output_tokens": 34},
		})
		return string(b)
	}
	serve := func(t *testing.T, contentType, body string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", contentType)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	const request = `{"model":"claude-test","messages":[{"role":"user","content":"look up the customer"}]}`
	call := func(t *testing.T, gw *Server) (int, string, RequestAudit) {
		t.Helper()
		srv := httptest.NewServer(gw.Routes())
		defer srv.Close()
		resp := postMessages(t, srv.URL, request)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), gw.audits.drain()[0]
	}

	t.Run("mask rewrites the text and nothing else", func(t *testing.T) {
		up := serve(t, "application/json", reply(leakText))
		status, body, a := call(t, guardedGateway(t, up.URL, "mask", discardLogger()))
		var got struct {
			ID      string `json:"id"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Usage struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("masked reply is not valid JSON: %v\n%s", err, body)
		}
		if status != 200 || got.Content[0].Text != wholeTextMask(leakText) || got.ID != "msg_1" || got.Usage.OutputTokens != 34 {
			t.Errorf("status %d, reply %s", status, body)
		}
		if a.ResponseAction != actionMask || len(a.ResponseRedactions) != len(leakValues) || a.UpstreamStatus != 200 || a.TokensOut != 34 {
			t.Errorf("report = %+v", a)
		}
	})

	t.Run("a clean reply is relayed byte for byte", func(t *testing.T) {
		clean := reply("Nothing on file for <that> customer & no notes.")
		up := serve(t, "application/json", clean)
		status, body, a := call(t, guardedGateway(t, up.URL, "mask", discardLogger()))
		if status != 200 || body != clean {
			t.Errorf("clean reply was altered: %s", body)
		}
		if a.ResponseGuard != model.ResponseScanned || a.ResponseAction != "" {
			t.Errorf("report = guard %q action %q", a.ResponseGuard, a.ResponseAction)
		}
	})

	t.Run("block refuses with a non-retryable status and keeps the bill", func(t *testing.T) {
		up := serve(t, "application/json", reply(leakText))
		status, body, a := call(t, guardedGateway(t, up.URL, "block", discardLogger()))
		if status != http.StatusUnprocessableEntity || !strings.Contains(body, "response blocked by gateway policy") {
			t.Errorf("status %d, body %s", status, body)
		}
		for _, v := range leakValues {
			if strings.Contains(body, v) {
				t.Errorf("refusal carries planted value %q", v)
			}
		}
		if a.ResponseAction != actionBlock || a.GatewayStatus != 422 || a.UpstreamStatus != 0 || a.TokensIn != 12 || a.TokensOut != 34 {
			t.Errorf("report = %+v", a)
		}
	})

	t.Run("a reply it cannot read is refused, not waved through", func(t *testing.T) {
		up := serve(t, "text/plain", "SSN 900-12-3456, not JSON at all")
		status, body, a := call(t, guardedGateway(t, up.URL, "mask", discardLogger()))
		if status != http.StatusBadGateway || strings.Contains(body, "900-12-3456") {
			t.Errorf("status %d, body %s", status, body)
		}
		if a.ResponseGuard != model.ResponseUnguardable || a.Error != model.GatewayErrResponseUnguardable {
			t.Errorf("report = guard %q error %q", a.ResponseGuard, a.Error)
		}
	})
}

// A citation quotes its source verbatim (a fetched page, a search result), so
// its cited_text is the reply's text too. Shapes are the documented ones: a
// citations_delta carries one whole citation; an unstreamed text block carries
// a citations array.
func TestResponseGuardMasksCitedText(t *testing.T) {
	const (
		said  = "The record on file confirms the customer's identity. "
		cited = "Customer Dana Reyes, SSN 900-12-3456, verified in person."
		path  = "content[0].citations[0].cited_text"
	)
	citation := map[string]any{"type": "char_location", "cited_text": cited,
		"document_index": 0, "document_title": "Intake form", "start_char_index": 0, "end_char_index": len(cited)}
	check := func(t *testing.T, body string, a RequestAudit) {
		t.Helper()
		if strings.Contains(body, "900-12-3456") {
			t.Errorf("cited_text carried the SSN to the caller: %s", body)
		}
		if !strings.Contains(body, `"cited_text":"Customer Dana Reyes, SSN [SSN], verified in person."`) ||
			!strings.Contains(body, `"document_title":"Intake form"`) {
			t.Errorf("citation not masked in place, or its other fields lost: %s", body)
		}
		if a.ResponseAction != actionMask || len(a.ResponseRedactions) != 1 ||
			a.ResponseRedactions[0].Path != path || cited[a.ResponseRedactions[0].Start:a.ResponseRedactions[0].End] != "900-12-3456" {
			t.Errorf("report = %+v", a.ResponseRedactions)
		}
	}

	t.Run("streamed citations_delta", func(t *testing.T) {
		var b strings.Builder
		ev := func(name string, payload any) {
			data, _ := json.Marshal(payload)
			fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", name, data)
		}
		ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1"}})
		ev("ping", map[string]any{"type": "ping"})
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": "", "citations": []any{}}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": said}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "citations_delta", "citation": citation}})
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		ev("message_stop", map[string]any{"type": "message_stop"})

		gw := guardedGateway(t, sseUpstream(t, b.String()).URL, "mask", discardLogger())
		srv := httptest.NewServer(gw.Routes())
		defer srv.Close()
		resp := postMessages(t, srv.URL, cleanStreamRequest)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if text, _ := anthropicStreamText(t, string(raw)); text != said {
			t.Errorf("text = %q", text)
		}
		check(t, string(raw), gw.audits.drain()[0])
	})

	t.Run("unstreamed citations array", func(t *testing.T) {
		reply, _ := json.Marshal(map[string]any{"id": "msg_1", "type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": said, "citations": []any{citation}}}})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(reply)
		}))
		defer up.Close()
		gw := guardedGateway(t, up.URL, "mask", discardLogger())
		srv := httptest.NewServer(gw.Routes())
		defer srv.Close()
		resp := postMessages(t, srv.URL, `{"model":"claude-test","messages":[{"role":"user","content":"look up the customer"}]}`)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		check(t, string(body), gw.audits.drain()[0])
	})
}

// anthropicBlocksSSE renders an Anthropic stream with one text block per
// entry of blocks, each cut every chunk bytes (an empty block gets one empty
// delta), and a ping between blocks. An entry "tool:NAME" is a tool_use block
// instead, with input {"q":"x"}; "tool:NAME:JSON" gives it that input, cut
// every chunk bytes with a ping after each input delta.
func anthropicBlocksSSE(blocks []string, chunk int) string {
	var b strings.Builder
	ev := func(name string, payload any) {
		data, _ := json.Marshal(payload)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", name, data)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1"}})
	for i, text := range blocks {
		if spec, ok := strings.CutPrefix(text, "tool:"); ok {
			name, input, custom := strings.Cut(spec, ":")
			ev("content_block_start", map[string]any{"type": "content_block_start", "index": i,
				"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": name, "input": map[string]any{}}})
			if !custom {
				ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"q":"x"}`}})
			}
			for j := 0; custom && j < len(input); j += chunk {
				ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": input[j:min(j+chunk, len(input))]}})
				ev("ping", map[string]any{"type": "ping"})
			}
			ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
			continue
		}
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": i,
			"content_block": map[string]any{"type": "text", "text": ""}})
		for j := 0; j < max(len(text), 1); j += chunk {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i,
				"delta": map[string]any{"type": "text_delta", "text": text[j:min(j+chunk, len(text))]}})
		}
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
		ev("ping", map[string]any{"type": "ping"})
	}
	ev("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}})
	ev("message_stop", map[string]any{"type": "message_stop"})
	return b.String()
}

// anthropicFraming checks that a stream is still one a client can follow —
// blocks open in order, every delta lands in the open block, each opened
// block closes before the next opens, and the message ends after the last —
// and returns the displayed text of each block.
func anthropicFraming(t *testing.T, raw string) map[int]string {
	t.Helper()
	texts := map[int]string{}
	open, last, ended := -1, -1, false
	for _, ev := range strings.Split(raw, "\n\n") {
		if strings.TrimSpace(ev) == "" {
			continue
		}
		var data string
		for _, line := range strings.Split(ev, "\n") {
			if rest, ok := strings.CutPrefix(line, "data: "); ok {
				data = rest
			}
		}
		var e struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatalf("malformed event %q: %v", ev, err)
		}
		if ended {
			t.Fatalf("event %s after message_stop", e.Type)
		}
		switch e.Type {
		case "content_block_start":
			if open != -1 || e.Index != last+1 {
				t.Fatalf("block %d opened while block %d open (last closed %d)", e.Index, open, last)
			}
			open = e.Index
		case "content_block_delta":
			if e.Index != open {
				t.Fatalf("delta for block %d while block %d open", e.Index, open)
			}
			if e.Delta.Type == "text_delta" {
				texts[e.Index] += e.Delta.Text
			}
		case "content_block_stop":
			if e.Index != open {
				t.Fatalf("stop for block %d while block %d open", e.Index, open)
			}
			open, last = -1, e.Index
		case "message_delta", "message_stop":
			if open != -1 {
				t.Fatalf("%s while block %d open", e.Type, open)
			}
			ended = e.Type == "message_stop"
		}
	}
	if !ended {
		t.Fatalf("stream did not end with message_stop")
	}
	return texts
}

// guardAnthropicStream runs a stream through the guard directly, fed to it
// feed bytes at a time, and returns what the caller would receive.
func guardAnthropicStream(action, stream string, feed int) (string, *responseGuard) {
	g := &responseGuard{
		chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: action, holdback: 64, channels: map[string]*textChannel{},
	}
	sg := &sseGuard{g: g, eg: &anthropicEventGuard{g: g}}
	var out []byte
	for i := 0; i < len(stream); i += feed {
		out = append(out, sg.feed([]byte(stream[i:min(i+feed, len(stream))]))...)
	}
	return string(append(out, sg.end()...)), g
}

func joinBlocks(texts map[int]string) string {
	last := -1
	for i := range texts {
		last = max(last, i)
	}
	var b strings.Builder
	for i := 0; i <= last; i++ {
		b.WriteString(texts[i])
	}
	return b.String()
}

// The regression test for consecutive text blocks. Citations split a reply
// into many text blocks, so "SSN 900-12-" can end one block and "3456" start
// the next; each block alone holds nothing a detector recognizes. The run of
// blocks is scanned as the one text a client displays.
func TestResponseGuardValueSplitAcrossTextBlocks(t *testing.T) {
	blocks := []string{"The number on file is SSN 900-12-", "3456, per the intake form."}
	gw := guardedGateway(t, sseUpstream(t, anthropicBlocksSSE(blocks, 5)).URL, "mask", discardLogger())
	srv := httptest.NewServer(gw.Routes())
	defer srv.Close()
	resp := postMessages(t, srv.URL, cleanStreamRequest)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if strings.Contains(string(raw), "900-12-") || strings.Contains(string(raw), "3456") {
		t.Fatalf("part of the split SSN reached the caller: %s", raw)
	}
	texts := anthropicFraming(t, string(raw))
	// The placeholder sits where the value began; the block holding its
	// tail loses the tail, so the joined text reads as one masked value.
	if texts[0] != "The number on file is SSN [SSN]" || texts[1] != ", per the intake form." {
		t.Errorf("blocks = %v", texts)
	}
	// One part per field, each located in the field it is in.
	reds := gw.audits.drain()[0].ResponseRedactions
	if len(reds) != 2 ||
		reds[0].Path != "content[0].text" || blocks[0][reds[0].Start:reds[0].End] != "900-12-" ||
		reds[1].Path != "content[1].text" || blocks[1][reds[1].Start:reds[1].End] != "3456" {
		t.Errorf("redactions = %+v", reds)
	}
}

// Wherever the block boundaries fall and however the deltas are cut, the run
// of blocks masks exactly as a scan of the joined text does, and the stream
// keeps the vendor's framing.
func TestResponseGuardTextBlocksAgreeWithWholeText(t *testing.T) {
	want := wholeTextMask(leakText)
	for _, chunk := range []int{1, 7, 64} {
		for p := 0; p <= len(leakText); p++ {
			// Two blocks split at p, and three with a 3-byte block at p, the
			// shape of a short cited phrase.
			q := min(p+3, len(leakText))
			for _, blocks := range [][]string{
				{leakText[:p], leakText[p:]},
				{leakText[:p], leakText[p:q], leakText[q:]},
			} {
				raw, _ := guardAnthropicStream(actionMask, anthropicBlocksSSE(blocks, chunk), 37)
				texts := anthropicFraming(t, raw)
				if got := joinBlocks(texts); got != want {
					t.Fatalf("chunk %d, blocks %q:\n got: %q\nwant: %q", chunk, blocks, got, want)
				}
				for _, v := range leakValues {
					if strings.Contains(raw, v) {
						t.Fatalf("chunk %d, blocks %q: %q reached the caller", chunk, blocks, v)
					}
				}
			}
		}
	}
}

// Under block, nothing of the split value goes out before the cut. Under
// detect, the stream is the vendor's, byte for byte, and both parts are
// reported.
func TestResponseGuardSplitAcrossBlocksBlockAndDetect(t *testing.T) {
	stream := anthropicBlocksSSE([]string{"The number on file is SSN 900-12-", "3456, per the intake form."}, 4)

	raw, g := guardAnthropicStream(actionBlock, stream, 11)
	if strings.Contains(raw, "900-") || !strings.Contains(raw, "response blocked by gateway policy") ||
		!strings.HasSuffix(raw, "\n\n") || !g.blocked {
		t.Errorf("block: %s", raw)
	}

	raw, g = guardAnthropicStream(actionDetect, stream, 11)
	if raw != stream || len(g.redactions) != 2 {
		t.Errorf("detect altered the stream or missed the value: %d redactions", len(g.redactions))
	}
}

// sseEvents splits a stream into its events, terminators kept.
func sseEvents(raw string) []string {
	var out []string
	for _, ev := range strings.SplitAfter(raw, "\n\n") {
		if strings.TrimSpace(ev) != "" {
			out = append(out, ev)
		}
	}
	return out
}

// withoutDeltas drops the text and tool-input deltas from a stream's events,
// leaving the events the guard must relay byte for byte and in order. (The
// guard rewrites text deltas, and sends a tool call's input as one delta.)
func withoutDeltas(raw string) []string {
	var out []string
	for _, ev := range sseEvents(raw) {
		if !strings.Contains(ev, `"type":"text_delta"`) && !strings.Contains(ev, `"type":"input_json_delta"`) {
			out = append(out, ev)
		}
	}
	return out
}

// sameEvents reports whether two streams carry the same events other than
// deltas, in the same order, and the same joined tool inputs.
func sameEvents(t *testing.T, got, want string) bool {
	t.Helper()
	if strings.Join(withoutDeltas(got), "") != strings.Join(withoutDeltas(want), "") {
		return false
	}
	gi, wi := anthropicToolInputs(t, got), anthropicToolInputs(t, want)
	if len(gi) != len(wi) {
		return false
	}
	for i, in := range wi {
		if gi[i] != in {
			return false
		}
	}
	return true
}

// anthropicToolInputs joins each block's input_json_delta fragments, as a
// client does before parsing the call.
func anthropicToolInputs(t *testing.T, raw string) map[int]string {
	t.Helper()
	inputs := map[int]string{}
	for _, ev := range sseEvents(raw) {
		_, data, _ := strings.Cut(ev, "data: ")
		var e struct {
			Index int `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &e); err != nil {
			t.Fatalf("malformed event %q: %v", ev, err)
		}
		if e.Delta.Type == "input_json_delta" {
			inputs[e.Index] += e.Delta.PartialJSON
		}
	}
	return inputs
}

// The regression test for a value split around a tool call. "SSN 900-12-",
// a tool_use block, then "3456": neither text block holds anything a detector
// recognizes. The text either side of the call is scanned as the one text a
// client shows, and the caller still gets every other event the vendor sent,
// byte for byte and in the vendor's order — the tool call included.
func TestResponseGuardValueSplitAroundToolBlock(t *testing.T) {
	stream := anthropicBlocksSSE([]string{"SSN 900-12-", "tool:lookup", "3456 on file."}, 3)
	raw, g := guardAnthropicStream(actionMask, stream, 9)
	texts := anthropicFraming(t, raw)
	if got := joinBlocks(texts); got != "SSN [SSN] on file." {
		t.Errorf("text = %q (blocks %v)", got, texts)
	}
	if strings.Contains(raw, "900-12-") || strings.Contains(raw, "3456") {
		t.Errorf("part of the split SSN reached the caller: %s", raw)
	}
	if !sameEvents(t, raw, stream) {
		t.Errorf("events other than text deltas changed or moved:\n got: %q\nwant: %q", withoutDeltas(raw), withoutDeltas(stream))
	}
	if len(g.redactions) != 2 || g.redactions[0].Path != "content[0].text" || g.redactions[1].Path != "content[2].text" {
		t.Errorf("redactions = %+v", g.redactions)
	}

	// Unstreamed, the same reply masks the same way.
	doc, _ := decodeObject([]byte(`{"content":[{"type":"text","text":"SSN 900-12-"},` +
		`{"type":"tool_use","id":"t","name":"lookup","input":{"q":"x"}},{"type":"text","text":"3456 on file."}]}`))
	ug := &responseGuard{chain: &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{}}
	anthropicGuardJSON(ug, doc)
	blocks := doc["content"].([]any)
	if got := blocks[0].(map[string]any)["text"].(string) + blocks[2].(map[string]any)["text"].(string); got != "SSN [SSN] on file." {
		t.Errorf("unstreamed text = %q", got)
	}
}

// A tool call's input is scanned too: it is held until the block stops, then
// walked leaf by leaf. A value split across input deltas is masked in a valid
// input; under block nothing of the input goes out; under detect the stream
// is the vendor's and the value is reported under the leaf's path.
func TestResponseGuardToolInput(t *testing.T) {
	input := `{"customer":{"ssn":"900-12-3456","note":"order ORD-123-45-6789"},"ids":[1,2]}`
	stream := anthropicBlocksSSE([]string{"Looking that up.", "tool:lookup:" + input}, 5)

	raw, g := guardAnthropicStream(actionMask, stream, 13)
	anthropicFraming(t, raw)
	if strings.Contains(raw, "900-12-3456") || strings.Contains(raw, `900-1`) {
		t.Errorf("tool input value reached the caller: %s", raw)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(anthropicToolInputs(t, raw)[1]), &got); err != nil {
		t.Fatalf("masked tool input is not JSON: %v", err)
	}
	cust := got["customer"].(map[string]any)
	if cust["ssn"] != "[SSN]" || cust["note"] != "order ORD-123-45-6789" || len(got["ids"].([]any)) != 2 {
		t.Errorf("masked input = %v", got)
	}
	if len(g.redactions) != 1 || g.redactions[0].Path != "content[1].input.customer.ssn" {
		t.Errorf("redactions = %+v", g.redactions)
	}

	raw, g = guardAnthropicStream(actionBlock, stream, 13)
	if strings.Contains(raw, "input_json_delta") || !strings.Contains(raw, "response blocked by gateway policy") || !g.blocked {
		t.Errorf("block: %s", raw)
	}

	raw, g = guardAnthropicStream(actionDetect, stream, 13)
	if raw != stream || len(g.redactions) != 1 {
		t.Errorf("detect altered the stream or missed the value: %d redactions", len(g.redactions))
	}

	// Nothing to mask: the input goes out as the vendor wrote it, in one
	// delta ahead of the pings that arrived between its fragments.
	clean := anthropicBlocksSSE([]string{"Looking that up.", `tool:lookup:{"q":"weather in Topeka"}`}, 4)
	raw, _ = guardAnthropicStream(actionMask, clean, 7)
	if !sameEvents(t, raw, clean) || strings.Count(raw, "input_json_delta") != 1 {
		t.Errorf("a clean tool call was rewritten:\n%s", raw)
	}

	// Unstreamed, the same input masks the same way under the same path.
	doc, _ := decodeObject([]byte(`{"content":[{"type":"tool_use","id":"t","name":"lookup","input":` + input + `}]}`))
	ug := &responseGuard{chain: &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{}}
	if !anthropicGuardJSON(ug, doc) || len(ug.redactions) != 1 || ug.redactions[0].Path != "content[0].input.customer.ssn" {
		t.Errorf("unstreamed tool input: redactions %+v", ug.redactions)
	}
}

// Wherever a tool call falls in the reply, and however the deltas are cut, the
// text masks exactly as a scan of the joined text does, the stream keeps the
// vendor's framing and order, and the unstreamed reply agrees.
func TestResponseGuardToolBlocksAgreeWithWholeText(t *testing.T) {
	want := wholeTextMask(leakText)
	for _, chunk := range []int{1, 7, 64} {
		for p := 0; p <= len(leakText); p++ {
			stream := anthropicBlocksSSE([]string{leakText[:p], "tool:lookup", leakText[p:]}, chunk)
			raw, _ := guardAnthropicStream(actionMask, stream, 37)
			if got := joinBlocks(anthropicFraming(t, raw)); got != want {
				t.Fatalf("chunk %d, tool at %d:\n got: %q\nwant: %q", chunk, p, got, want)
			}
			if !sameEvents(t, raw, stream) {
				t.Fatalf("chunk %d, tool at %d: events other than text deltas changed or moved", chunk, p)
			}
			for _, v := range leakValues {
				if strings.Contains(raw, v) {
					t.Fatalf("chunk %d, tool at %d: %q reached the caller", chunk, p, v)
				}
			}
		}
	}
}

// A tool call whose input is more than the guard holds goes out unscanned,
// and the stream says so: refused under fail-closed, relayed and flagged
// under fail-open, never waved through as scanned.
func TestResponseGuardToolInputPastTheCap(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 4 << 10
	input := `{"blob":"` + strings.Repeat("a", 8<<10) + ` 900-12-3456"}`
	stream := anthropicBlocksSSE([]string{"Writing the file.", "tool:write:" + input}, 512)

	for _, failClosed := range []bool{true, false} {
		g := &responseGuard{
			chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
			action: actionMask, holdback: 64, channels: map[string]*textChannel{},
		}
		sg := &sseGuard{g: g, eg: &anthropicEventGuard{g: g}, failClosed: failClosed}
		var out []byte
		for _, ev := range sseEvents(stream) {
			out = append(out, sg.feed([]byte(ev))...)
		}
		out = append(out, sg.end()...)
		if !sg.unguardable {
			t.Errorf("failClosed=%v: an unscanned tool input did not mark the reply unguardable", failClosed)
		}
		if failClosed {
			if strings.Contains(string(out), "900-12-3456") || !strings.Contains(string(out), "GATEWAY_FAIL_MODE=closed") {
				t.Errorf("fail-closed relayed the unscanned input: %.200s", out)
			}
			continue
		}
		anthropicFraming(t, string(out))
		if anthropicToolInputs(t, string(out))[1] != input {
			t.Errorf("fail-open did not relay the input as sent")
		}
	}
}

// A vendor that follows a held tail with block after block of nothing makes
// the guard neither slower per event nor hold without limit. Empty text opens
// no field, so each release walks the same short list (it used to walk one
// entry per empty block); and the events held behind the tail are capped,
// past which the run of text ends.
func TestResponseGuardHoldIsBounded(t *testing.T) {
	blocks := []string{"The number on file is SSN 900-12-"}
	for range 3000 {
		blocks = append(blocks, "")
	}
	blocks = append(blocks, "3456, per the intake form.")
	stream := anthropicBlocksSSE(blocks, 5)

	g := &responseGuard{
		chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{},
	}
	sg := &sseGuard{g: g, eg: &anthropicEventGuard{g: g}}
	var out []byte
	most := 0
	for _, ev := range strings.SplitAfter(stream, "\n\n") {
		out = append(out, sg.feed([]byte(ev))...)
		if ch, ok := g.channels[anthropicTextRun]; ok {
			most = max(most, len(ch.fields))
		}
	}
	out = append(out, sg.end()...)
	if most > 2 {
		t.Errorf("the channel grew to %d fields: one per empty block", most)
	}
	texts := anthropicFraming(t, string(out))
	if got := joinBlocks(texts); got != "The number on file is SSN [SSN], per the intake form." {
		t.Errorf("text = %q", got)
	}

	// Past the cap the run ends, and the halves are scanned apart.
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 4 << 10
	raw, g := guardAnthropicStream(actionMask, stream, 512)
	if got := joinBlocks(anthropicFraming(t, raw)); got != "The number on file is SSN 900-12-3456, per the intake form." || len(g.redactions) != 0 {
		t.Errorf("past the cap the run should have ended: %q", got)
	}
	if !g.runCut {
		t.Error("the run was cut while it held text, and the guard did not say so")
	}
}

// The regression test for a cut run going unreported. A vendor that pads a
// reply with more events than the guard holds gets a split value past it;
// the report used to say "scanned". It now says unguardable, as an oversized
// event's does, and the reply is still relayed under fail-closed: whether to
// refuse it is the owner's call, not the guard's.
func TestResponseGuardCutRunIsMarked(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 4 << 10
	blocks := []string{"The number on file is SSN 900-12-"}
	for range 200 {
		blocks = append(blocks, "tool:lookup")
	}
	blocks = append(blocks, "3456, per the intake form.")
	t.Setenv("GATEWAY_FAIL_MODE", "closed")
	gw := guardedGateway(t, sseUpstream(t, anthropicBlocksSSE(blocks, 5)).URL, "mask", discardLogger())
	srv := httptest.NewServer(gw.Routes())
	defer srv.Close()
	resp := postMessages(t, srv.URL, cleanStreamRequest)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	anthropicFraming(t, string(raw)) // relayed whole, not refused
	a := gw.audits.drain()[0]
	if a.ResponseGuard != model.ResponseUnguardable || a.Error != "" {
		t.Errorf("response_guard %q, error %q: want unguardable and no error", a.ResponseGuard, a.Error)
	}

	// A cut reply the guard then refused for a value it found was not
	// relayed: its report says block and scanned, not "relayed flagged".
	blocked := append(append([]string{}, blocks[:len(blocks)-1]...), "3456, per the intake form. Call 415-555-0132.")
	gw = guardedGateway(t, sseUpstream(t, anthropicBlocksSSE(blocked, 5)).URL, "block", discardLogger())
	srvB := httptest.NewServer(gw.Routes())
	defer srvB.Close()
	resp = postMessages(t, srvB.URL, cleanStreamRequest)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if a := gw.audits.drain()[0]; !strings.Contains(string(raw), "response blocked by gateway policy") ||
		a.ResponseAction != actionBlock || a.ResponseGuard != model.ResponseScanned {
		t.Errorf("blocked after a cut: response_guard %q, response_action %q", a.ResponseGuard, a.ResponseAction)
	}

	// Under the cap nothing is cut, and the report says scanned.
	maxHeldEventBytes = 4 << 20
	gw = guardedGateway(t, sseUpstream(t, anthropicBlocksSSE(blocks, 5)).URL, "mask", discardLogger())
	srv2 := httptest.NewServer(gw.Routes())
	defer srv2.Close()
	resp = postMessages(t, srv2.URL, cleanStreamRequest)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(raw), "900-12-") || gw.audits.drain()[0].ResponseGuard != model.ResponseScanned {
		t.Errorf("under the cap: %.300s", raw)
	}
}

// Finished tool calls waiting behind a text tail count against the cap
// until they go out. They once did not: a reply of tool call after tool
// call behind "SSN 900-12-" was held whole, however large, and never marked.
func TestResponseGuardFinishedToolCallsCountAgainstTheCap(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 4 << 10
	blocks := []string{"The number on file is SSN 900-12-"}
	for range 20 {
		blocks = append(blocks, `tool:lookup:{"q":"`+strings.Repeat("x", 1<<10)+`"}`)
	}
	blocks = append(blocks, "3456, per the intake form.")
	stream := strings.ReplaceAll(anthropicBlocksSSE(blocks, 512), "event: ping\ndata: {\"type\":\"ping\"}\n\n", "")

	g := &responseGuard{
		chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{},
	}
	eg := &anthropicEventGuard{g: g}
	sg := &sseGuard{g: g, eg: eg}
	in, sent, most := 0, 0, 0
	for _, ev := range sseEvents(stream) {
		in += len(ev)
		sent += len(sg.feed([]byte(ev)))
		most = max(most, in-sent)
	}
	sg.end()
	if most > 3*maxHeldEventBytes || !g.runCut || eg.heldBytes != 0 {
		t.Errorf("held up to %d bytes against a %d-byte cap (runCut=%v, heldBytes left %d)",
			most, maxHeldEventBytes, g.runCut, eg.heldBytes)
	}
}

// A reply whose held events cross the cap only as its content ends is not
// cut: message_delta ends the run anyway, so nothing is scanned in halves and
// the reply is not marked.
func TestResponseGuardCapAtTheEndIsNoCut(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 4 << 10
	g := &responseGuard{
		chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{},
	}
	eg := &anthropicEventGuard{g: g}
	sg := &sseGuard{g: g, eg: eg}
	head := sseEvents(anthropicBlocksSSE([]string{"Your reference is SSN 900-12-3456"}, 5))
	for _, ev := range head[:len(head)-3] { // up to the block's stop; drop ping, message_delta, message_stop
		sg.feed([]byte(ev))
	}
	for eg.heldBytes <= maxHeldEventBytes {
		sg.feed([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
	}
	out := string(sg.feed([]byte(head[len(head)-2]))) + string(sg.feed([]byte(head[len(head)-1])))
	if g.runCut || strings.Contains(out, "900-12-3456") {
		t.Errorf("runCut=%v at a cap crossed by message_delta; out %.200s", g.runCut, out)
	}
}

// The cap on a tool call's input counts the input. It used to count every
// held delta's SSE framing too, so a 1 MB input sent four bytes at a time
// (about 130 bytes of framing per four of input) was given up on long before
// 4 MB, and under fail-closed the reply was refused. Scaled down 256 times so
// it runs in seconds under -race, in the same proportions: the input is a
// quarter of the cap, sent four bytes at a time, and the stream with its
// framing is over eight times the cap.
func TestResponseGuardToolInputCapCountsInput(t *testing.T) {
	// The scaled-down cap tests no longer run at the production value, so pin
	// it here: the README promises 4 MB, and a lower cap sends more replies out
	// unscanned under fail-open.
	if maxHeldEventBytes != 4<<20 {
		t.Fatalf("the production cap is %d bytes, want 4 MiB (the README's 4 MB)", maxHeldEventBytes)
	}
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 16 << 10
	input := `{"path":"notes.txt","content":"` + strings.Repeat("lorem ipsum ", (maxHeldEventBytes/4)/12) + `SSN 900-12-3456"}`
	// No ping after every fragment here: queued pings are held events, and
	// the cap rightly counts those.
	stream := strings.ReplaceAll(anthropicBlocksSSE([]string{"Writing the file.", "tool:write:" + input}, 4),
		"event: ping\ndata: {\"type\":\"ping\"}\n\n", "")
	g := &responseGuard{
		chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{},
	}
	if len(stream) < 4*maxHeldEventBytes {
		t.Fatalf("the stream is %d bytes, under 4 times the %d-byte cap: too small to prove framing is not counted", len(stream), maxHeldEventBytes)
	}
	sg := &sseGuard{g: g, eg: &anthropicEventGuard{g: g}, failClosed: true}
	out := string(sg.feed([]byte(stream))) + string(sg.end())
	if sg.unguardable || sg.stopped {
		t.Fatalf("a %d-byte tool input was given up on (unguardable=%v, stopped=%v)", len(input), sg.unguardable, sg.stopped)
	}
	if strings.Contains(out, "900-12-3456") || !strings.Contains(anthropicToolInputs(t, out)[1], "SSN [SSN]") {
		t.Errorf("the input was not scanned")
	}
}

// The unstreamed reply scans its text blocks as one text, too, across a tool
// call between them.
func TestResponseGuardUnstreamedSplitAcrossTextBlocks(t *testing.T) {
	doc, _ := decodeObject([]byte(`{"content":[` +
		`{"type":"text","text":"The number on file is SSN 900-12-"},` +
		`{"type":"text","text":"3456, per the intake form. Call 415-555-"},` +
		`{"type":"tool_use","id":"t","name":"x","input":{}},` +
		`{"type":"text","text":"0132 later."}]}`))
	g := &responseGuard{chain: &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: actionMask, holdback: 64, channels: map[string]*textChannel{}}
	if !anthropicGuardJSON(g, doc) {
		t.Fatal("reply not changed")
	}
	var got []string
	for _, b := range doc["content"].([]any) {
		if text, ok := b.(map[string]any)["text"].(string); ok {
			got = append(got, text)
		}
	}
	want := []string{"The number on file is SSN [SSN]", ", per the intake form. Call [PHONE]", " later."}
	if strings.Join(got, "|") != strings.Join(want, "|") || len(g.redactions) != 4 {
		t.Errorf("blocks = %q, redactions = %+v", got, g.redactions)
	}
}

// The OpenAI dialect: text in choices[].delta.content, released by the finish
// chunk, terminated by [DONE]; logprobs would restate the masked text.
func TestResponseGuardOpenAIStream(t *testing.T) {
	var b strings.Builder
	chunk := func(delta map[string]any, finish any, logprobs any) {
		choice := map[string]any{"index": 0, "delta": delta, "finish_reason": finish}
		if logprobs != nil {
			choice["logprobs"] = logprobs
		}
		data, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion.chunk", "created": 1789000000,
			"model": "test-model", "choices": []any{choice},
		})
		fmt.Fprintf(&b, "data: %s\n\n", data)
	}
	chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
	for i := 0; i < len(leakText); i += 6 {
		piece := leakText[i:min(i+6, len(leakText))]
		chunk(map[string]any{"content": piece}, nil,
			map[string]any{"content": []any{map[string]any{"token": piece}}})
	}
	chunk(map[string]any{}, "stop", nil)
	b.WriteString("data: [DONE]\n\n")
	upstream := sseUpstream(t, b.String())

	t.Setenv("GATEWAY_RESPONSE_GUARD", "on")
	gw := newDualRouteServer(t, upstream.URL, upstream.URL)
	srv := httptest.NewServer(gw.Routes())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"look up the customer"}]}`))
	req.Header.Set("Authorization", "Bearer "+testClientKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	for _, v := range leakValues {
		if strings.Contains(string(raw), v) {
			t.Errorf("planted value %q reached the caller", v)
		}
	}
	if !strings.HasSuffix(string(raw), "data: [DONE]\n\n") {
		t.Errorf("stream does not end with the [DONE] sentinel: %q", raw[max(0, len(raw)-80):])
	}
	var text string
	sawFinish := false
	for _, ev := range strings.Split(string(raw), "\n\n") {
		data, ok := strings.CutPrefix(ev, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var parsed struct {
			ID      string      `json:"id"`
			Created json.Number `json:"created"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
				Logprobs     any     `json:"logprobs"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			t.Fatalf("malformed chunk %q: %v", data, err)
		}
		if parsed.ID != "chatcmpl-1" || parsed.Created.String() != "1789000000" {
			t.Errorf("chunk envelope changed: %s", data)
		}
		c := parsed.Choices[0]
		if c.Logprobs != nil {
			t.Errorf("logprobs relayed beside a guarded reply: %s", data)
		}
		if sawFinish && c.Delta.Content != "" {
			t.Errorf("text arrived after the finish chunk: %s", data)
		}
		sawFinish = sawFinish || c.FinishReason != nil
		text += c.Delta.Content
	}
	if text != wholeTextMask(leakText) {
		t.Errorf("streamed mask differs from the whole-text mask\n got: %q\nwant: %q", text, wholeTextMask(leakText))
	}
	a := gw.audits.drain()[0]
	if a.ResponseAction != actionMask || len(a.ResponseRedactions) != len(leakValues) ||
		a.ResponseRedactions[0].Path != "choices[0].message.content" {
		t.Errorf("report = %+v", a)
	}
}

// A stream that arrives still compressed cannot be scanned. It is refused
// before a byte is written under fail-closed, and relayed flagged under
// fail-open — never held waiting for an event boundary that will not come.
func TestResponseGuardUnreadableStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("guarded request forwarded the caller's Accept-Encoding: %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, "\x1b\x03not-really-brotli")
	}))
	defer upstream.Close()

	for _, mode := range []string{"closed", "open"} {
		t.Setenv("GATEWAY_FAIL_MODE", mode)
		gw := guardedGateway(t, upstream.URL, "mask", discardLogger())
		srv := httptest.NewServer(gw.Routes())
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(cleanStreamRequest))
		req.Header.Set("Authorization", "Bearer "+testClientKey)
		req.Header.Set("Accept-Encoding", "br")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		srv.Close()

		a := gw.audits.drain()[0]
		if a.ResponseGuard != model.ResponseUnguardable {
			t.Errorf("fail-%s: response_guard = %q", mode, a.ResponseGuard)
		}
		wantStatus, wantErr := http.StatusBadGateway, model.GatewayErrResponseUnguardable
		if mode == "open" {
			wantStatus, wantErr = http.StatusOK, ""
		}
		if resp.StatusCode != wantStatus || a.Error != wantErr {
			t.Errorf("fail-%s: status %d, error %q", mode, resp.StatusCode, a.Error)
		}
	}
}

// When the guard stops scanning — the vendor ends the stream with an error of
// its own, or an event too large to hold forces the fail-open bypass — the
// text it was still holding goes out first. Otherwise the caller's reply has
// a hole in it exactly one holdback wide.
func TestResponseGuardReleasesHeldTextBeforeItStopsScanning(t *testing.T) {
	const held = "Short reply, still inside the holdback."
	delta := func(text string) string {
		data, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text}})
		return "event: content_block_delta\ndata: " + string(data) + "\n\n"
	}
	newGuard := func(failClosed bool) *sseGuard {
		g := &responseGuard{
			chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
			action: actionMask, holdback: 64, channels: map[string]*textChannel{},
		}
		return &sseGuard{g: g, eg: &anthropicEventGuard{g: g}, failClosed: failClosed}
	}

	t.Run("vendor error mid-stream", func(t *testing.T) {
		sg := newGuard(true)
		vendorError := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
		out := string(sg.feed([]byte(delta(held)+vendorError))) + string(sg.end())
		text, types := anthropicStreamText(t, out)
		if text != held || types[len(types)-1] != "error" {
			t.Errorf("text %q, events %v", text, types)
		}
	})

	t.Run("oversized event under fail-open", func(t *testing.T) {
		sg := newGuard(false)
		huge := "data: " + strings.Repeat("x", maxSSELineBytes+1)
		out := string(sg.feed([]byte(delta(held) + huge)))
		at := strings.Index(out, huge)
		if !sg.unguardable || at < 0 {
			t.Fatalf("oversized event was not relayed under fail-open (unguardable=%v)", sg.unguardable)
		}
		if text, _ := anthropicStreamText(t, out[:at]); text != held {
			t.Errorf("held text ahead of the bypass = %q, want %q", text, held)
		}
	})
}
