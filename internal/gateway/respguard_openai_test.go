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
