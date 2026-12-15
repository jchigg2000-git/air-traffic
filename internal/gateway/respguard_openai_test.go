package gateway

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/jchigg2000-git/air-traffic/internal/gateway/detect"
)

// OpenAI tool-call arguments: tool_calls[].function.arguments, and in a
// stream the delta.tool_calls[].function.arguments fragments. Synthetic
// values only.

const openAIToolArgs = `{"customer":{"ssn":"900-12-3456","note":"order ORD-123-45-6789"},"phone":"415-555-0132","ids":[1,2]}`

func newTestResponseGuard(action string) *responseGuard {
	return &responseGuard{
		chain:  &detect.Chain{Detectors: []detect.Detector{detect.NewRegex()}},
		action: action, holdback: 64, channels: map[string]*textChannel{},
	}
}

// openAIToolCall is one call in a test stream: its arguments, cut into the
// fragments the vendor sends them in.
type openAIToolCall struct {
	name  string
	frags []string
}

// openAIToolSSE renders an OpenAI chat-completions stream: a role chunk, text
// cut every textChunk bytes, then each call (id and name with its first
// fragment, the rest as bare argument fragments), the finish chunk, a usage
// chunk and [DONE].
func openAIToolSSE(text string, textChunk int, calls []openAIToolCall) string {
	var b strings.Builder
	chunk := func(delta map[string]any, finish any) {
		data, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion.chunk", "created": 1789000000, "model": "test-model",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "logprobs": nil, "finish_reason": finish}},
		})
		fmt.Fprintf(&b, "data: %s\n\n", data)
	}
	chunk(map[string]any{"role": "assistant", "content": ""}, nil)
	for i := 0; i < len(text); i += textChunk {
		chunk(map[string]any{"content": text[i:min(i+textChunk, len(text))]}, nil)
	}
	for n, c := range calls {
		for j, f := range c.frags {
			tc := map[string]any{"index": n, "function": map[string]any{"arguments": f}}
			if j == 0 {
				tc["id"], tc["type"] = fmt.Sprintf("call_%d", n), "function"
				tc["function"].(map[string]any)["name"] = c.name
			}
			chunk(map[string]any{"tool_calls": []any{tc}}, nil)
		}
	}
	chunk(map[string]any{}, "tool_calls")
	b.WriteString(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1789000000,"model":"test-model","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":7,"total_tokens":16}}` + "\n\n")
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// fragments cuts s every n bytes.
func fragments(s string, n int) []string {
	var out []string
	for i := 0; i < len(s); i += n {
		out = append(out, s[i:min(i+n, len(s))])
	}
	return out
}

func guardOpenAIStream(action, stream string, feed int, failClosed bool) (string, *sseGuard) {
	g := newTestResponseGuard(action)
	sg := &sseGuard{g: g, eg: &openAIEventGuard{g: g}, failClosed: failClosed}
	var out []byte
	for i := 0; i < len(stream); i += feed {
		out = append(out, sg.feed([]byte(stream[i:min(i+feed, len(stream))]))...)
	}
	return string(append(out, sg.end()...)), sg
}

// openAIStreamParts reassembles what a client's SDK would: the text, each
// call's arguments by index, and the order of the chunk kinds it saw. It
// fails on a malformed chunk, a call whose id or name does not come first, or
// anything after [DONE].
func openAIStreamParts(t *testing.T, raw string) (text string, args map[int]string, kinds []string) {
	t.Helper()
	args = map[int]string{}
	started := map[int]bool{}
	done := false
	for _, ev := range sseEvents(raw) {
		data, ok := strings.CutPrefix(strings.TrimSpace(ev), "data: ")
		if !ok {
			t.Fatalf("event without data: %q", ev)
		}
		if done {
			t.Fatalf("event after [DONE]: %q", ev)
		}
		if data == "[DONE]" {
			done = true
			kinds = append(kinds, "done")
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Role      string `json:"role"`
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string  `json:"name"`
							Arguments *string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage any `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("malformed chunk %q: %v", data, err)
		}
		if len(c.Choices) == 0 {
			kinds = append(kinds, "usage")
			continue
		}
		d := c.Choices[0].Delta
		switch {
		case c.Choices[0].FinishReason != nil:
			kinds = append(kinds, "finish")
		case len(d.ToolCalls) > 0:
			kinds = append(kinds, "tool")
		case d.Role != "":
			kinds = append(kinds, "role")
		default:
			kinds = append(kinds, "text")
		}
		text += d.Content
		for _, tc := range d.ToolCalls {
			if !started[tc.Index] {
				if tc.ID == "" || tc.Function.Name == "" {
					t.Fatalf("call %d's first chunk has no id or name: %s", tc.Index, data)
				}
				started[tc.Index] = true
			}
			if tc.Function.Arguments != nil {
				args[tc.Index] += *tc.Function.Arguments
			}
		}
	}
	if !done {
		t.Fatalf("stream did not end with [DONE]")
	}
	return text, args, kinds
}

// compact drops consecutive repeats: the guard folds a call's argument
// chunks into its first, and text into fewer chunks, never reorders them.
func compact(kinds []string) string {
	var out []string
	for _, k := range kinds {
		if len(out) == 0 || out[len(out)-1] != k {
			out = append(out, k)
		}
	}
	return strings.Join(out, ",")
}

// maskedArgs is the reference answer: the unstreamed guard on the whole
// arguments string.
func maskedArgs(t *testing.T, args string) (string, []Redaction) {
	t.Helper()
	g := newTestResponseGuard(actionMask)
	doc, _ := decodeObject([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,` +
		`"tool_calls":[{"id":"call_0","type":"function","function":{"name":"lookup","arguments":` +
		mustJSON(args) + `}}]},"finish_reason":"tool_calls"}]}`))
	openAIGuardJSON(g, doc)
	msg := doc["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	fn := msg["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	return fn["arguments"].(string), g.redactions
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Unstreamed: the arguments string is parsed and walked leaf by leaf, masked
// in place, and still parses; the order-number lookalike survives.
func TestResponseGuardOpenAIToolArgumentsUnstreamed(t *testing.T) {
	out, found := maskedArgs(t, openAIToolArgs)
	if strings.Contains(out, "900-12-3456") || strings.Contains(out, "415-555-0132") {
		t.Fatalf("a value in the arguments reached the caller: %s", out)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("masked arguments are not JSON: %v", err)
	}
	cust := got["customer"].(map[string]any)
	if cust["ssn"] != "[SSN]" || cust["note"] != "order ORD-123-45-6789" || got["phone"] != "[PHONE]" {
		t.Errorf("masked arguments = %s", out)
	}
	paths := []string{}
	for _, r := range found {
		paths = append(paths, r.Path)
	}
	sort.Strings(paths)
	if strings.Join(paths, " ") != "choices[0].message.tool_calls[0].function.arguments.customer.ssn "+
		"choices[0].message.tool_calls[0].function.arguments.phone" {
		t.Errorf("redaction paths = %v", paths)
	}
}

// Streamed, the whole arguments in one fragment.
func TestResponseGuardOpenAIToolArgumentsOneFragment(t *testing.T) {
	stream := openAIToolSSE("Looking that up.", 5, []openAIToolCall{{"lookup", []string{openAIToolArgs}}})
	raw, sg := guardOpenAIStream(actionMask, stream, 11, true)
	if strings.Contains(raw, "900-12-3456") || strings.Contains(raw, "415-555-0132") {
		t.Fatalf("a value in the arguments reached the caller: %s", raw)
	}
	want, _ := maskedArgs(t, openAIToolArgs)
	text, args, kinds := openAIStreamParts(t, raw)
	if args[0] != want || text != "Looking that up." {
		t.Errorf("args = %q, text = %q", args[0], text)
	}
	if got := compact(kinds); got != "role,text,tool,finish,usage,done" {
		t.Errorf("chunk order = %s", got)
	}
	if len(sg.g.redactions) != 2 || !strings.HasPrefix(sg.g.redactions[0].Path, "choices[0].message.tool_calls[0].function.arguments.") {
		t.Errorf("redactions = %+v", sg.g.redactions)
	}
}

// Streamed, the arguments cut at every fragment size, so each value is split
// across fragments: the joined arguments mask exactly as the unstreamed guard
// masks the whole string, the chunks keep the vendor's order, and no
// fragment of a value reaches the caller.
func TestResponseGuardOpenAIToolArgumentsSplitAcrossFragments(t *testing.T) {
	want, wantFound := maskedArgs(t, openAIToolArgs)
	second := `{"to":"dana.reyes@example.org"}`
	wantSecond, _ := maskedArgs(t, second)
	for n := 1; n <= len(openAIToolArgs); n++ {
		stream := openAIToolSSE("Looking that up for you now.", 3, []openAIToolCall{
			{"lookup", fragments(openAIToolArgs, n)}, {"email", fragments(second, n)},
		})
		for _, feed := range []int{1, 29, 4096} {
			raw, sg := guardOpenAIStream(actionMask, stream, feed, true)
			for _, v := range []string{"900-12-3456", "900-1", "415-555-0132", "dana.reyes@example.org"} {
				if strings.Contains(raw, v) {
					t.Fatalf("fragment %d, feed %d: %q reached the caller", n, feed, v)
				}
			}
			_, args, kinds := openAIStreamParts(t, raw)
			if args[0] != want || args[1] != wantSecond {
				t.Fatalf("fragment %d, feed %d: args = %q / %q", n, feed, args[0], args[1])
			}
			if got := compact(kinds); got != "role,text,tool,finish,usage,done" {
				t.Fatalf("fragment %d, feed %d: chunk order = %s", n, feed, got)
			}
			if len(sg.g.redactions) != len(wantFound)+1 || sg.unguardable {
				t.Fatalf("fragment %d, feed %d: redactions %+v, unguardable %v", n, feed, sg.g.redactions, sg.unguardable)
			}
		}
	}

	// Random fragment boundaries, too.
	rng := rand.New(rand.NewSource(7))
	for range 200 {
		var frags []string
		for rest := openAIToolArgs; rest != ""; {
			k := min(len(rest), 1+rng.Intn(12))
			frags, rest = append(frags, rest[:k]), rest[k:]
		}
		raw, _ := guardOpenAIStream(actionMask, openAIToolSSE("", 1, []openAIToolCall{{"lookup", frags}}), 1+rng.Intn(64), true)
		if _, args, _ := openAIStreamParts(t, raw); args[0] != want {
			t.Fatalf("fragments %q: args = %q", frags, args[0])
		}
	}
}

// block refuses the stream; detect reports and relays it untouched; a clean
// call goes out with its arguments as the vendor wrote them, in one chunk.
func TestResponseGuardOpenAIToolArgumentsBlockDetectClean(t *testing.T) {
	stream := openAIToolSSE("Looking that up.", 5, []openAIToolCall{{"lookup", fragments(openAIToolArgs, 4)}})

	raw, sg := guardOpenAIStream(actionBlock, stream, 13, true)
	if strings.Contains(raw, "900-12-3456") || strings.Contains(raw, `"tool_calls"`) ||
		!strings.Contains(raw, "response blocked by gateway policy") || !sg.g.blocked {
		t.Errorf("block: %s", raw)
	}

	raw, sg = guardOpenAIStream(actionDetect, stream, 13, true)
	if raw != stream || len(sg.g.redactions) != 2 {
		t.Errorf("detect altered the stream or missed values: %d redactions", len(sg.g.redactions))
	}

	clean := `{"q":"weather in Topeka"}`
	raw, sg = guardOpenAIStream(actionMask, openAIToolSSE("Checking.", 4, []openAIToolCall{{"weather", fragments(clean, 3)}}), 7, true)
	_, args, _ := openAIStreamParts(t, raw)
	if args[0] != clean || strings.Count(raw, `"arguments"`) != 1 || len(sg.g.redactions) != 0 {
		t.Errorf("a clean call was changed:\n%s", raw)
	}
}

// Arguments past the cap go out unscanned and mark the reply unguardable:
// refused under fail-closed, relayed and flagged under fail-open. The cap
// counts the arguments, not each fragment's framing.
func TestResponseGuardOpenAIToolArgumentsPastTheCap(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 4 << 10
	input := `{"blob":"` + strings.Repeat("a", 8<<10) + ` 900-12-3456"}`
	stream := openAIToolSSE("Writing the file.", 8, []openAIToolCall{{"write", fragments(input, 512)}})

	raw, sg := guardOpenAIStream(actionMask, stream, 4096, true)
	if !sg.unguardable || strings.Contains(raw, "900-12-3456") || !strings.Contains(raw, "GATEWAY_FAIL_MODE=closed") {
		t.Errorf("fail-closed: unguardable=%v, relayed: %.300s", sg.unguardable, raw)
	}
	raw, sg = guardOpenAIStream(actionMask, stream, 4096, false)
	if !sg.unguardable {
		t.Errorf("fail-open: an unscanned call did not mark the reply unguardable")
	}
	if _, args, _ := openAIStreamParts(t, raw); args[0] != input {
		t.Errorf("fail-open did not relay the arguments as sent")
	}

	// Under the cap, arguments sent four bytes at a time are held and scanned:
	// framing is not what is counted.
	maxHeldEventBytes = 64 << 10
	input = `{"content":"` + strings.Repeat("lorem ipsum ", 40<<10/12) + `SSN 900-12-3456"}`
	raw, sg = guardOpenAIStream(actionMask, openAIToolSSE("", 1, []openAIToolCall{{"write", fragments(input, 4)}}), 1<<16, true)
	if sg.unguardable || sg.stopped || strings.Contains(raw, "900-12-3456") {
		t.Fatalf("a 40 KB call in 4-byte fragments was given up on (unguardable=%v, stopped=%v)", sg.unguardable, sg.stopped)
	}
	if _, args, _ := openAIStreamParts(t, raw); !strings.Contains(args[0], "SSN [SSN]") {
		t.Errorf("the arguments were not scanned")
	}
}

// Text on both sides of a call is still one text, and keeps its place: a
// value split around the call is masked, and the chunks come out text, call,
// text. A call that starts and finishes in one chunk goes out in that chunk.
func TestResponseGuardOpenAITextAroundToolCall(t *testing.T) {
	head := `data: {"id":"c","choices":[{"index":0,"delta":`
	stream := head + `{"role":"assistant","content":"The number on file is SSN 900-12-"},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"note","arguments":"{\"x\":"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":0,"function":{"arguments":"\"900-12-3456\"}"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"content":"3456, done."},"finish_reason":null}]}` + "\n\n" +
		head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	for _, feed := range []int{1, 17, 4096} {
		raw, _ := guardOpenAIStream(actionMask, stream, feed, true)
		text, args, kinds := openAIStreamParts(t, raw)
		if text != "The number on file is SSN [SSN], done." || args[0] != `{"x":"[SSN]"}` {
			t.Fatalf("feed %d: text %q, args %q", feed, text, args[0])
		}
		if got := compact(kinds); got != "role,text,tool,text,finish,done" {
			t.Fatalf("feed %d: chunk order = %s", feed, got)
		}
	}

	one := head + `{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"note","arguments":"{\"x\":\"900-12-3456\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	raw, _ := guardOpenAIStream(actionMask, one, 4096, true)
	if _, args, kinds := openAIStreamParts(t, raw); args[0] != `{"x":"[SSN]"}` || compact(kinds) != "finish,done" {
		t.Errorf("one-chunk call: args %q, kinds %v", args[0], kinds)
	}
}

// streamArgValues lists, per call index, every function.arguments value a
// stream carried, in order, as raw JSON (a string stays quoted, an object
// stays an object).
func streamArgValues(t *testing.T, raw string) map[int][]string {
	t.Helper()
	out := map[int][]string{}
	for _, ev := range sseEvents(raw) {
		data, _ := strings.CutPrefix(strings.TrimSpace(ev), "data: ")
		if data == "[DONE]" {
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index    int `json:"index"`
						Function struct {
							Arguments json.RawMessage `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("malformed chunk %q: %v", data, err)
		}
		for _, ch := range c.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if len(tc.Function.Arguments) > 0 && string(tc.Function.Arguments) != "null" {
					out[tc.Index] = append(out[tc.Index], string(tc.Function.Arguments))
				}
			}
		}
	}
	return out
}

// Arguments sent as a JSON object instead of a string (non-conforming vendors
// and proxies): scanned leaf by leaf like the string form, reported under the
// same paths, and relayed as an object — unstreamed and streamed. Before, the
// streamed object reached the caller as an empty string, and the unstreamed
// one went out unscanned.
func TestResponseGuardOpenAIToolArgumentsAsObject(t *testing.T) {
	wantStr, wantFound := maskedArgs(t, openAIToolArgs)
	var wantObj map[string]any
	if err := json.Unmarshal([]byte(wantStr), &wantObj); err != nil {
		t.Fatal(err)
	}
	sameObject := func(where, got string) {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(got), &m); err != nil {
			t.Fatalf("%s: arguments are not an object: %s", where, got)
		}
		a, _ := json.Marshal(m)
		b, _ := json.Marshal(wantObj)
		if string(a) != string(b) {
			t.Fatalf("%s: arguments = %s, want %s", where, a, b)
		}
	}
	paths := func(rs []Redaction) string {
		var p []string
		for _, r := range rs {
			p = append(p, r.Path)
		}
		sort.Strings(p)
		return strings.Join(p, " ")
	}
	var want []string
	for _, r := range wantFound {
		want = append(want, r.Path)
	}
	sort.Strings(want)

	// Streamed: the object in the call's first chunk, or in a later one.
	head := `data: {"id":"c","choices":[{"index":0,"delta":`
	first := head + `{"role":"assistant","tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"lookup","arguments":` + openAIToolArgs + `}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	later := head + `{"role":"assistant","tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"lookup"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":0,"function":{"arguments":` + openAIToolArgs + `}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	for name, stream := range map[string]string{"first chunk": first, "later chunk": later} {
		for _, feed := range []int{1, 23, 4096} {
			raw, sg := guardOpenAIStream(actionMask, stream, feed, true)
			if strings.Contains(raw, "900-12-3456") || strings.Contains(raw, "415-555-0132") || sg.unguardable {
				t.Fatalf("%s, feed %d: a value reached the caller (unguardable=%v): %s", name, feed, sg.unguardable, raw)
			}
			vals := streamArgValues(t, raw)
			if len(vals[0]) != 1 {
				t.Fatalf("%s, feed %d: arguments values = %q", name, feed, vals[0])
			}
			sameObject(name, vals[0][0])
			if got := paths(sg.g.redactions); got != strings.Join(want, " ") {
				t.Errorf("%s, feed %d: redaction paths = %s", name, feed, got)
			}
		}
	}

	// Unstreamed.
	g := newTestResponseGuard(actionMask)
	doc, _ := decodeObject([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,` +
		`"tool_calls":[{"id":"call_0","type":"function","function":{"name":"lookup","arguments":` +
		openAIToolArgs + `}}]},"finish_reason":"tool_calls"}]}`))
	if !openAIGuardJSON(g, doc) {
		t.Fatal("unstreamed: an object's values were not masked")
	}
	body, _ := encodeObject(doc)
	var reply struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	sameObject("unstreamed", string(reply.Choices[0].Message.ToolCalls[0].Function.Arguments))
	if got := paths(g.redactions); got != strings.Join(want, " ") {
		t.Errorf("unstreamed redaction paths = %s", got)
	}

	// An object first, then string fragments: neither is lost, both scanned.
	mixed := head + `{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"lookup","arguments":{"a":"900-12-3456"}}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":0,"function":{"arguments":"{\"b\":\"900-12-"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":0,"function":{"arguments":"3456\"}"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	raw, _ := guardOpenAIStream(actionMask, mixed, 4096, true)
	if got := streamArgValues(t, raw)[0]; strings.Join(got, " ") != `{"a":"[SSN]"} "{\"b\":\"[SSN]\"}"` {
		t.Errorf("object then strings: arguments values = %q", got)
	}
}

// A vendor that pads every chunk (Azure's content_filter_results, an empty
// content, a repeated role) and cuts an arguments string a quarter the size
// of the cap into 1-byte fragments: the padding is framing, not held, so the
// call is scanned under the cap — not refused under fail-closed — and what
// the guard really holds never passes the cap. Before, each padded chunk was
// held whole and counted, and the call was given up on at the cap.
//
// The scenario is the production one (a 1 MB call under the 4 MB cap) scaled
// down 256 times so it runs in seconds under -race: the same 1-byte
// fragments, the same padding per chunk, and the same proportions — the call
// is a quarter of the cap, and the padded stream is over a hundred times it.
func TestResponseGuardOpenAIToolArgumentsPaddedChunksUnderTheCap(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 16 << 10
	input := `{"blob":"` + strings.Repeat("lorem ipsum ", (maxHeldEventBytes/4)/12) + `SSN 900-12-3456"}`
	want, _ := maskedArgs(t, input)
	g := newTestResponseGuard(actionMask)
	o := &openAIEventGuard{g: g}
	sg := &sseGuard{g: g, eg: o, failClosed: true}
	filter := `"content_filter_results":{"hate":{"filtered":false,"severity":"safe"},"self_harm":{"filtered":false,"severity":"safe"},` +
		`"sexual":{"filtered":false,"severity":"safe"},"violence":{"filtered":false,"severity":"safe"}}`
	chunk := func(delta, finish string) []byte {
		return []byte(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1789000000,"model":"test-model",` +
			`"choices":[{"index":0,"delta":` + delta + `,"logprobs":null,"finish_reason":` + finish + `,` + filter + `}]}` + "\n\n")
	}
	held := func() (n int) {
		for _, w := range o.queue {
			n += len(w.ev) + len(w.text)
		}
		for _, c := range o.calls {
			n += c.input.Len()
		}
		return n + len(sg.buf)
	}
	var out []byte
	peak, fed := 0, 0
	feed := func(b []byte) {
		fed += len(b)
		out = append(out, sg.feed(b)...)
		peak = max(peak, held())
	}
	feed(chunk(`{"role":"assistant","content":""}`, "null"))
	for i := 0; i < len(input); i++ {
		tc := `{"index":0,"function":{"arguments":` + mustJSON(input[i:i+1]) + `}}`
		if i == 0 {
			tc = `{"index":0,"id":"call_0","type":"function","function":{"name":"write","arguments":` + mustJSON(input[:1]) + `}}`
		}
		feed(chunk(`{"role":"assistant","content":"","tool_calls":[`+tc+`]}`, "null"))
		if sg.stopped {
			break
		}
	}
	feed(chunk(`{"content":""}`, `"tool_calls"`))
	feed([]byte("data: [DONE]\n\n"))
	out = append(out, sg.end()...)

	if sg.unguardable || sg.stopped {
		t.Fatalf("a %d-byte call in padded 1-byte fragments was given up on (unguardable=%v, stopped=%v)", len(input), sg.unguardable, sg.stopped)
	}
	if fed < 100*maxHeldEventBytes {
		t.Fatalf("the padded stream is %d bytes, under 100 times the %d-byte cap: too small to prove the padding is not held", fed, maxHeldEventBytes)
	}
	if peak > maxHeldEventBytes {
		t.Errorf("the guard held %d bytes, past the %d-byte cap", peak, maxHeldEventBytes)
	}
	raw := string(out)
	if strings.Contains(raw, "900-12-3456") {
		t.Fatal("the value reached the caller")
	}
	if _, args, _ := openAIStreamParts(t, raw); args[0] != want {
		t.Errorf("arguments altered: got %d bytes, want the unstreamed guard's %d", len(args[0]), len(want))
	}
}

// A vendor that repeats the call's id, type and function.name on every
// fragment and cuts an arguments string a quarter the size of the cap into
// 1-byte fragments: the repeats carry nothing new, so they are folded into
// the held first chunk and not counted; the call is scanned under the cap —
// not refused under fail-closed — and what the guard holds never passes the
// cap. Before, every such chunk was held whole and counted, and the call was
// given up on.
//
// Scaled down 256 times from the production cap, in the same proportions, as
// TestResponseGuardOpenAIToolArgumentsPaddedChunksUnderTheCap is.
func TestResponseGuardOpenAIToolArgumentsRepeatedCallFieldsUnderTheCap(t *testing.T) {
	defer func(was int) { maxHeldEventBytes = was }(maxHeldEventBytes)
	maxHeldEventBytes = 16 << 10
	input := `{"blob":"` + strings.Repeat("lorem ipsum ", (maxHeldEventBytes/4)/12) + `SSN 900-12-3456"}`
	want, _ := maskedArgs(t, input)
	g := newTestResponseGuard(actionMask)
	o := &openAIEventGuard{g: g}
	sg := &sseGuard{g: g, eg: o, failClosed: true}
	chunk := func(delta, finish string) []byte {
		return []byte(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1789000000,"model":"test-model",` +
			`"choices":[{"index":0,"delta":` + delta + `,"logprobs":null,"finish_reason":` + finish + `}]}` + "\n\n")
	}
	held := func() (n int) {
		for _, w := range o.queue {
			n += len(w.ev) + len(w.text)
		}
		for _, c := range o.calls {
			n += c.input.Len()
		}
		return n + len(sg.buf)
	}
	var out []byte
	peak, fed := 0, 0
	feed := func(b []byte) {
		fed += len(b)
		out = append(out, sg.feed(b)...)
		peak = max(peak, held())
	}
	feed(chunk(`{"role":"assistant","content":null}`, "null"))
	for i := 0; i < len(input); i++ {
		tc := `{"index":0,"id":"call_0","type":"function","function":{"name":"write","arguments":` + mustJSON(input[i:i+1]) + `}}`
		feed(chunk(`{"tool_calls":[`+tc+`]}`, "null"))
		if sg.stopped {
			break
		}
	}
	feed(chunk(`{}`, `"tool_calls"`))
	feed([]byte("data: [DONE]\n\n"))
	out = append(out, sg.end()...)

	if sg.unguardable || sg.stopped {
		t.Fatalf("a %d-byte call in 1-byte fragments repeating id/type/name was given up on (unguardable=%v, stopped=%v)", len(input), sg.unguardable, sg.stopped)
	}
	if fed < 50*maxHeldEventBytes {
		t.Fatalf("the stream is %d bytes, under 50 times the %d-byte cap: too small to prove the repeats are not held", fed, maxHeldEventBytes)
	}
	if peak > maxHeldEventBytes {
		t.Errorf("the guard held %d bytes, past the %d-byte cap", peak, maxHeldEventBytes)
	}
	raw := string(out)
	if strings.Contains(raw, "900-12-3456") {
		t.Fatal("the value reached the caller")
	}
	if _, args, _ := openAIStreamParts(t, raw); args[0] != want {
		t.Errorf("arguments altered: got %d bytes, want the unstreamed guard's %d", len(args[0]), len(want))
	}
}

// A fragment that changes a call's id, type or name is not a repeat: it goes
// out as the vendor sent it, in its place, and only later fragments repeating
// the new value are folded.
func TestResponseGuardOpenAIToolCallChangedFieldsKept(t *testing.T) {
	head := `data: {"id":"c","choices":[{"index":0,"delta":`
	frag := func(id, typ, name, args string) string {
		return head + `{"tool_calls":[{"index":0,"id":"` + id + `","type":"` + typ + `","function":{"name":"` + name +
			`","arguments":` + mustJSON(args) + `}}]},"finish_reason":null}]}` + "\n\n"
	}
	stream := frag("call_0", "function", "note", `{"x":"900-12-`) +
		frag("call_0", "function", "note", `34`) +
		frag("call_9", "function", "note", `56`) +
		frag("call_9", "function", "memo", `"`) +
		frag("call_9", "function", "memo", `}`) +
		head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	for _, feed := range []int{1, 23, 4096} {
		raw, sg := guardOpenAIStream(actionMask, stream, feed, true)
		if sg.unguardable || strings.Contains(raw, "900-12-3456") {
			t.Fatalf("feed %d: unguardable=%v or the value reached the caller: %s", feed, sg.unguardable, raw)
		}
		var ids, names []string
		for _, ev := range sseEvents(raw) {
			data, _ := strings.CutPrefix(strings.TrimSpace(ev), "data: ")
			if data == "[DONE]" {
				continue
			}
			var c struct {
				Choices []struct {
					Delta struct {
						ToolCalls []struct {
							ID       string `json:"id"`
							Function struct {
								Name string `json:"name"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(data), &c); err != nil {
				t.Fatalf("malformed chunk %q: %v", data, err)
			}
			for _, ch := range c.Choices {
				for _, tc := range ch.Delta.ToolCalls {
					if tc.ID != "" {
						ids = append(ids, tc.ID)
					}
					if tc.Function.Name != "" {
						names = append(names, tc.Function.Name)
					}
				}
			}
		}
		if strings.Join(ids, ",") != "call_0,call_9" || strings.Join(names, ",") != "note,memo" {
			t.Errorf("feed %d: ids %v, names %v; want each change kept once, repeats folded", feed, ids, names)
		}
		if _, args, _ := openAIStreamParts(t, raw); args[0] != `{"x":"[SSN]"}` {
			t.Errorf("feed %d: args %q", feed, args[0])
		}
	}
}

// Spans reported for a choice's text around a tool call are the unstreamed
// guard's: a value after the call is reported at its offset from the start of
// the reply's text, not from 0 again, and a value split across the call is
// reported once. Before, the first restarted at 0 and the second came twice.
func TestResponseGuardOpenAISpansAroundToolCall(t *testing.T) {
	cases := []struct{ pre, post string }{
		{"The number on file is SSN 900-12-", "3456, done."},
		{"Before the call, nothing. ", "After it: SSN 900-12-3456 and phone 415-555-0132."},
		{"First SSN 900-12-3456, then ", "a second SSN 900-12-3457 after the call."},
		{"", "Only after: SSN 900-12-3456."},
		{"Split mid-value SSN 9", "00-12-3456 here, and " + strings.Repeat("filler ", 30) + "SSN 900-12-3458."},
	}
	textSpans := func(rs []Redaction) string {
		var out []string
		for _, r := range rs {
			if r.Path == openAITextPath(0) {
				out = append(out, fmt.Sprintf("%s@%d-%d", r.Type, r.Start, r.End))
			}
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	for _, c := range cases {
		g := newTestResponseGuard(actionMask)
		doc, _ := decodeObject([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":` + mustJSON(c.pre+c.post) +
			`,"tool_calls":[{"id":"call_0","type":"function","function":{"name":"note","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
		openAIGuardJSON(g, doc)
		want := textSpans(g.redactions)
		if want == "" {
			t.Fatalf("%q: the unstreamed guard found nothing", c.pre+c.post)
		}
		head := `data: {"id":"c","choices":[{"index":0,"delta":`
		for _, size := range []int{1, 3, 7, 1000} {
			stream := head + `{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"
			for _, part := range fragments(c.pre, size) {
				stream += head + `{"content":` + mustJSON(part) + `},"finish_reason":null}]}` + "\n\n"
			}
			stream += head + `{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"note","arguments":"{"}}]},"finish_reason":null}]}` + "\n\n" +
				head + `{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":null}]}` + "\n\n"
			for _, part := range fragments(c.post, size) {
				stream += head + `{"content":` + mustJSON(part) + `},"finish_reason":null}]}` + "\n\n"
			}
			stream += head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
			for _, feed := range []int{1, 64, 1 << 16} {
				raw, sg := guardOpenAIStream(actionMask, stream, feed, true)
				if got := textSpans(sg.g.redactions); got != want {
					t.Errorf("%q, text cut every %d, fed %d: streamed spans %q, unstreamed %q", c.pre+"|"+c.post, size, feed, got, want)
				}
				if text, _, _ := openAIStreamParts(t, raw); strings.Contains(text, "900-12-345") || strings.Contains(text, "415-555-0132") || strings.Contains(text, "00-12-3456") {
					t.Errorf("%q, text cut every %d, fed %d: a value reached the caller", c.pre+"|"+c.post, size, feed)
				}
				// Detect reports the same spans and relays the text untouched.
				if _, dg := guardOpenAIStream(actionDetect, stream, feed, true); textSpans(dg.g.redactions) != want {
					t.Errorf("%q detect, text cut every %d, fed %d: streamed spans %q, unstreamed %q", c.pre+"|"+c.post, size, feed, textSpans(dg.g.redactions), want)
				}
			}
		}
	}
}

// openAIStreamOrder lists what a stream carries, in order, as a client sees
// it: "text:<content>" (consecutive text joined), "call<n>" for the chunk that
// starts call n, "finish" and "done". Later fragments of a call are skipped.
func openAIStreamOrder(t *testing.T, raw string) []string {
	t.Helper()
	var out []string
	seen := map[int]bool{}
	for _, ev := range sseEvents(raw) {
		data, _ := strings.CutPrefix(strings.TrimSpace(ev), "data: ")
		if data == "[DONE]" {
			out = append(out, "done")
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index int `json:"index"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("malformed chunk %q: %v", data, err)
		}
		for _, ch := range c.Choices {
			if s := ch.Delta.Content; s != "" {
				if n := len(out); n > 0 && strings.HasPrefix(out[n-1], "text:") {
					out[n-1] += s
				} else {
					out = append(out, "text:"+s)
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				if !seen[tc.Index] {
					seen[tc.Index] = true
					out = append(out, fmt.Sprintf("call%d", tc.Index))
				}
			}
			if ch.FinishReason != nil {
				out = append(out, "finish")
			}
		}
	}
	return out
}

// Text between two tool calls of one choice reaches the caller between them,
// as the vendor sent it — not after the second call, which is where its held
// tail used to come out — and a value split inside it is still masked. So
// does text between the second and third, and a value split across a call.
func TestResponseGuardOpenAITextBetweenToolCallsKeepsOrder(t *testing.T) {
	type seg struct {
		text string // text the vendor sends before the call; "" for none
		call bool
	}
	cases := []struct {
		vendor []seg
		want   []string
	}{
		{
			[]seg{{"Looking it up. ", true}, {"Then SSN 900-12-3456 noted. ", true}, {"All done.", false}},
			[]string{"text:Looking it up. ", "call0", "text:Then SSN [SSN] noted. ", "call1", "text:All done.", "finish", "done"},
		},
		{
			[]seg{{"", true}, {"Phone 415-555-0132 and SSN 900-12-3456.", true}, {"", true}, {"x", false}},
			[]string{"call0", "text:Phone [PHONE] and SSN [SSN].", "call1", "call2", "text:x", "finish", "done"},
		},
	}
	head := `data: {"id":"c","choices":[{"index":0,"delta":`
	for ci, c := range cases {
		for _, size := range []int{1, 2, 5, 11, 1000} {
			stream := head + `{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"
			n := 0
			for _, s := range c.vendor {
				for _, part := range fragments(s.text, size) {
					stream += head + `{"content":` + mustJSON(part) + `},"finish_reason":null}]}` + "\n\n"
				}
				if s.call {
					stream += head + fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":"call_%d","type":"function","function":{"name":"note","arguments":"{\"v\":"}}]},"finish_reason":null}]}`, n, n) + "\n\n" +
						head + fmt.Sprintf(`{"tool_calls":[{"index":%d,"function":{"arguments":"\"900-12-3456\"}"}}]},"finish_reason":null}]}`, n) + "\n\n"
					n++
				}
			}
			stream += head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
			for _, feed := range []int{1, 64, 1 << 16} {
				raw, _ := guardOpenAIStream(actionMask, stream, feed, true)
				if got := openAIStreamOrder(t, raw); strings.Join(got, "|") != strings.Join(c.want, "|") {
					t.Fatalf("case %d, text cut every %d, fed %d:\n got  %q\n want %q", ci, size, feed, got, c.want)
				}
				if _, args, _ := openAIStreamParts(t, raw); args[0] != `{"v":"[SSN]"}` {
					t.Fatalf("case %d: args %q", ci, args[0])
				}
			}
		}
	}

	// A value split across the second call is still joined and masked.
	stream := head + `{"content":"a"},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"note","arguments":"{}"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"content":"SSN 900-12-"},"finish_reason":null}]}` + "\n\n" +
		head + `{"tool_calls":[{"index":1,"id":"call_1","type":"function","function":{"name":"note","arguments":"{}"}}]},"finish_reason":null}]}` + "\n\n" +
		head + `{"content":"3456 end"},"finish_reason":null}]}` + "\n\n" +
		head + `{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	raw, _ := guardOpenAIStream(actionMask, stream, 4096, true)
	got := strings.Join(openAIStreamOrder(t, raw), "|")
	if strings.Contains(raw, "3456") || !strings.HasPrefix(got, "text:a|call0|text:SSN ") || !strings.Contains(got, "|call1|") {
		t.Errorf("value split across the second call: %s", got)
	}
}
