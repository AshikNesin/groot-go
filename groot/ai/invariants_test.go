package ai

// Implicit invariants of package ai, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY samples generated inputs with a fixed seed or fuzzes
// (evidence), and a TestFixed_ test is an invariant that did
// not hold when the test was written: the code is fixed and the test stays. The provider API is the one thing mocked: invWire is an
// http.RoundTripper standing in for the network.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mrand "math/rand"
	"math/rand/v2"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"time"
)

// invChunks is a response body that arrives in the given pieces.
type invChunks struct{ pieces [][]byte }

func (c *invChunks) Read(p []byte) (int, error) {
	for len(c.pieces) > 0 && len(c.pieces[0]) == 0 {
		c.pieces = c.pieces[1:]
	}
	if len(c.pieces) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.pieces[0])
	c.pieces[0] = c.pieces[0][n:]
	return n, nil
}
func (c *invChunks) Close() error { return nil }

// invWire answers every request with one status and a body cut at the
// given offsets, and records what was sent where.
type invWire struct {
	status int
	body   string
	cuts   []int
	sent   []*http.Request
}

func (w *invWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
	w.sent = append(w.sent, r)
	var pieces [][]byte
	last := 0
	for _, cut := range w.cuts {
		pieces = append(pieces, []byte(w.body[last:cut]))
		last = cut
	}
	pieces = append(pieces, []byte(w.body[last:]))
	status := w.status
	if status == 0 {
		status = 200
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: &invChunks{pieces: pieces}, Request: r}, nil
}

func invClient(t *testing.T, wire *invWire, cfg Config) *Client {
	t.Helper()
	cfg.HTTPClient = &http.Client{Transport: wire}
	if cfg.Getenv == nil {
		cfg.Getenv = env(nil)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ── server-sent events ──────────────────────────────────────────────────

const invAnthropicStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":7}}}` + "\n\n" +
	"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
	": a comment\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hel"}}` + "\n\n" +
	`data:{"type":"content_block_delta","delta":{"type":"text_delta","text":"lo, \u00e9\n"}}` + "\n\n" +
	"data: {\"type\":\"content_block_delta\",\n" +
	"data: \"delta\":{\"type\":\"text_delta\",\"text\":\"data: \\ud83d\\ude00\"}}\n\n" +
	`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hidden"}}` + "\n\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":3}}` + "\n\n" +
	`data: {"type":"message_stop"}` + "\n\n" +
	`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"after the end"}}` + "\n\n"

const invOpenAIStream = `data: {"model":"gpt-x","choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n" +
	`data: {"choices":[{"delta":{"content":"Hel"}}]}` + "\n\n" +
	": keep-alive\n\n" +
	`data: {"choices":[{"delta":{"content":"lo, \u00e9\n"}},{"delta":{"content":"data: \ud83d\ude00"}}]}` + "\n\n" +
	`data: {"choices":[{"delta":{},"finish_reason":"length"}]}` + "\n\n" +
	`data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\n" +
	"data: [DONE]\n\n" +
	`data: {"choices":[{"delta":{"content":"after the end"}}]}` + "\n\n"

// Invariant: a stream reads the same however the network cuts it: the
// deltas, their order, the whole text, the stop reason, the model and
// the token counts do not depend on where chunk boundaries fall, on LF
// or CRLF line ends, and nothing after the end marker is read.
// EXHAUSTIVE over every single cut offset, every pair of offsets 37
// bytes apart, and one byte at a time, for the Anthropic and the
// OpenAI-compatible stream, with LF and with CRLF.
func TestInvariant_StreamIsIndependentOfChunking(t *testing.T) {
	for _, c := range []struct {
		name, model, stream, wantModel string
		cfg                            Config
	}{
		{"anthropic", "anthropic/claude-x", invAnthropicStream, "claude-x", Config{APIKey: "k"}},
		{"openai", "openai/gpt-x", invOpenAIStream, "gpt-x", Config{APIKey: "k"}},
	} {
		for _, lineEnd := range []string{"\n", "\r\n"} {
			stream := strings.ReplaceAll(c.stream, "\n", lineEnd)
			var cutSets [][]int
			cutSets = append(cutSets, nil)
			for i := 0; i <= len(stream); i++ {
				cutSets = append(cutSets, []int{i})
				if i+37 <= len(stream) {
					cutSets = append(cutSets, []int{i, i + 37})
				}
			}
			every := make([]int, len(stream))
			for i := range every {
				every[i] = i
			}
			cutSets = append(cutSets, every)
			for _, cuts := range cutSets {
				wire := &invWire{body: stream, cuts: cuts}
				c.cfg.Model = c.model
				client := invClient(t, wire, c.cfg)
				call, err := client.buildCall("hi", nil, Options{})
				if err != nil {
					t.Fatal(err)
				}
				var deltas []string
				res, err := client.backend.Stream(context.Background(), call, func(d string) error { deltas = append(deltas, d); return nil })
				if err != nil {
					t.Fatalf("%s, cuts %v: %v", c.name, cuts, err)
				}
				if got := strings.Join(deltas, "|"); got != "Hel|lo, \u00e9\n|data: \U0001F600" {
					t.Fatalf("%s, cuts %v: deltas %q", c.name, cuts, got)
				}
				if res.Text() != "Hello, \u00e9\ndata: \U0001F600" || res.StopReason != StopLength || res.Model != c.wantModel ||
					res.Usage != (Usage{InputTokens: 7, OutputTokens: 3}) || len(res.Content) != 1 {
					t.Fatalf("%s, cuts %v: %+v", c.name, cuts, res)
				}
			}
		}
	}
}

func invEvents(body io.Reader) ([]string, error) {
	var events []string
	err := readSSE(body, func(d []byte) (bool, error) {
		events = append(events, string(d))
		return string(d) == "stop", nil
	})
	return events, err
}

// FuzzReadSSE: for any bytes, the events read do not depend on how the
// bytes are chunked, the reader never panics, and no event is empty or
// the end marker. PROPERTY (fuzzing).
func FuzzReadSSE(f *testing.F) {
	for _, s := range []string{invAnthropicStream, invOpenAIStream, "", "data: a\n\n", "data: a", "data:a\ndata:b\n\n", "data: [DONE]\n\ndata: x\n\n", "\n\n\n",
		"data\n\n", "data:\n\n", "event: x\n\n", "data: a\r\n\r\ndata: b\r\n\r\n", "data: a\rdata: b\r\r", ":\n", "data:  two spaces\n\n", "data: stop\n\ndata: more\n\n",
		"data: \xff\xfe\n\n", "id: 1\nretry: 5\ndata: x\n\n", " data: indented\n\n", "DATA: upper\n\n"} {
		f.Add(s, 1)
		f.Add(s, 7)
	}
	f.Fuzz(func(t *testing.T, s string, cut int) {
		whole, errWhole := invEvents(strings.NewReader(s))
		if len(s) > 0 {
			cut = ((cut % len(s)) + len(s)) % len(s)
		} else {
			cut = 0
		}
		split, errSplit := invEvents(&invChunks{pieces: [][]byte{[]byte(s[:cut]), []byte(s[cut:])}})
		var bytewise [][]byte
		for i := 0; i < len(s); i++ {
			bytewise = append(bytewise, []byte{s[i]})
		}
		single, errSingle := invEvents(&invChunks{pieces: bytewise})
		if !reflect.DeepEqual(whole, split) || !reflect.DeepEqual(whole, single) || (errWhole == nil) != (errSplit == nil) || (errWhole == nil) != (errSingle == nil) {
			t.Fatalf("stream %q: whole %q (%v), cut at %d %q (%v), bytewise %q (%v)", s, whole, errWhole, cut, split, errSplit, single, errSingle)
		}
		for i, e := range whole {
			if e == "" || e == "[DONE]" || (e == "stop" && i != len(whole)-1) {
				t.Fatalf("stream %q: events %q", s, whole)
			}
		}
	})
}

// ── reasoning effort and stop reasons ───────────────────────────────────

// Invariant: clamping a reasoning effort is idempotent, never raises it,
// never exceeds the model's maximum, keeps an effort at or under the
// maximum as asked, and gives none to a model that takes none.
// EXHAUSTIVE over 18 model ids x the 6 levels.
func TestInvariant_ClampReasoningEffort(t *testing.T) {
	order := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	rank := map[string]int{"minimal": 0, "low": 1, "medium": 2, "high": 3, "xhigh": 4, "max": 5}
	models := map[string]string{
		"kimi-k3": "max", "moonshot/KIMI-K3-turbo": "max", "deepseek-v4": "xhigh", "glm-5.2": "xhigh", "qwen3.8-plus": "xhigh", "GLM-5.2-Air": "xhigh",
		"kimi-k2": "", "qwen3.7": "", "mimo-v2": "", "MiniMax-M2": "", "gpt-5": "high", "claude-sonnet-5-5": "high", "": "high", "glm-5x2": "high",
		"deepseek-v3": "high", "qwen3.80": "xhigh", "unknown-model": "high", "kimi-k30": "max",
	}
	for model, wantMax := range models {
		if got := MaxReasoningEffort(model); got != wantMax {
			t.Errorf("MaxReasoningEffort(%q) = %q, want %q", model, got, wantMax)
			continue
		}
		for _, asked := range order {
			got := ClampReasoningEffort(model, asked)
			if wantMax == "" {
				if got != "" {
					t.Errorf("Clamp(%q, %q) = %q for a model with no effort control", model, asked, got)
				}
				continue
			}
			want := asked
			if rank[asked] > rank[wantMax] {
				want = wantMax
			}
			if _, known := rank[got]; !known || got != want || rank[got] > rank[asked] || rank[got] > rank[wantMax] {
				t.Errorf("Clamp(%q, %q) = %q, want %q", model, asked, got, want)
			}
			if again := ClampReasoningEffort(model, got); again != got {
				t.Errorf("Clamp(%q, %q) = %q, then %q", model, asked, got, again)
			}
		}
	}
}

// Invariant: the effort a backend receives is the one asked on a
// catalog provider's own endpoint, and the clamped one on a custom
// endpoint or a fake backend; no effort asked is no effort sent.
// EXHAUSTIVE over 3 endpoints x 2 models x 7 efforts.
func TestInvariant_ReasoningByEndpoint(t *testing.T) {
	for _, c := range []struct {
		name    string
		cfg     Config
		clamped bool
	}{
		{"catalog", Config{Provider: "openrouter"}, false},
		{"custom endpoint", Config{Provider: "openrouter", BaseURL: "https://gateway.example.com/v1"}, true},
		{"unknown provider", Config{Provider: "acme", BaseURL: "https://gateway.example.com/v1"}, true},
	} {
		for model, max := range map[string]string{"kimi-k2": "", "deepseek-v4": "xhigh"} {
			for _, asked := range []string{"", "minimal", "low", "medium", "high", "xhigh", "max"} {
				c.cfg.Model = model
				call, err := invClient(t, &invWire{}, c.cfg).buildCall("hi", nil, Options{Reasoning: asked})
				if err != nil {
					t.Fatal(err)
				}
				want := asked
				if c.clamped && asked != "" && max == "" {
					want = ""
				}
				if c.clamped && asked == "max" && max == "xhigh" {
					want = "xhigh"
				}
				if call.Reasoning != want {
					t.Errorf("%s, %s, asked %q: sent %q, want %q", c.name, model, asked, call.Reasoning, want)
				}
			}
		}
	}
}

// Invariant: every finish reason a provider can send maps to one of the
// six stop reasons, an unknown one is a normal stop, and a response is
// an error exactly when it stopped with error, aborted or refusal.
// EXHAUSTIVE over the listed reasons and the six stop reasons x a
// message or none.
func TestInvariant_StopReasonsAreTotal(t *testing.T) {
	known := map[StopReason]bool{StopDone: true, StopLength: true, StopToolUse: true, StopRefusal: true, StopError: true, StopAborted: true}
	for reason, want := range map[string][2]StopReason{
		"end_turn": {StopDone, StopDone}, "stop": {StopDone, StopDone}, "stop_sequence": {StopDone, StopDone}, "": {StopDone, StopDone},
		"max_tokens": {StopLength, StopDone}, "length": {StopDone, StopLength}, "tool_use": {StopToolUse, StopDone},
		"tool_calls": {StopDone, StopToolUse}, "function_call": {StopDone, StopToolUse}, "refusal": {StopRefusal, StopDone},
		"content_filter": {StopDone, StopRefusal}, "pause_turn": {StopDone, StopDone}, "something new": {StopDone, StopDone}, "MAX_TOKENS": {StopDone, StopDone},
	} {
		a, o := anthropicStop(reason), openaiStop(reason)
		if a != want[0] || o != want[1] || !known[a] || !known[o] {
			t.Errorf("finish reason %q: anthropic %q, openai %q", reason, a, o)
		}
	}
	for reason, want := range map[StopReason][2]string{
		StopDone: {"", ""}, StopLength: {"", ""}, StopToolUse: {"", ""}, "never heard of it": {"", ""},
		StopError:   {"AI request error", "why"},
		StopAborted: {"AI request aborted", "why"},
		StopRefusal: {"AI request refused", "AI request refused: why"},
	} {
		for i, msg := range []string{"", "why"} {
			err := assertOK(&Response{StopReason: reason, ErrorMessage: msg})
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != want[i] {
				t.Errorf("assertOK(%q, message %q) = %q, want %q", reason, msg, got, want[i])
			}
		}
	}
}

// ── where keys go ───────────────────────────────────────────────────────

// Invariant: a provider's key from the environment is sent only to that
// provider's own host; a custom endpoint gets only the key given in
// Config (except Anthropic, whose endpoint may be replaced); no request
// ever carries another provider's key; and an Anthropic client's
// embeddings go to OpenAI with OpenAI's key, never Anthropic's.
// EXHAUSTIVE over 8 providers x 2 endpoints x 2 key sources, for a
// completion and for an embedding.
func TestInvariant_KeysGoOnlyWhereTheyBelong(t *testing.T) {
	vars := map[string]string{"CLOUDFLARE_ACCOUNT_ID": "acct", "CLOUDFLARE_GATEWAY_ID": "gw"}
	keyOf := map[string]string{}
	for name, info := range providers {
		vars[info.keyEnv] = "env-key-of-" + name
		keyOf["env-key-of-"+name] = name
	}
	hosts := map[string]string{
		"anthropic": "api.anthropic.com", "openai": "api.openai.com", "openrouter": "openrouter.ai", "groq": "api.groq.com", "xai": "api.x.ai",
		"mistral": "api.mistral.ai", "deepseek": "api.deepseek.com", "cloudflare-ai-gateway": "gateway.ai.cloudflare.com",
	}
	if len(providers) != len(hosts) {
		t.Fatalf("the catalog has %d providers: extend this test", len(providers))
	}
	keysIn := func(r *http.Request) []string {
		var found []string
		for _, values := range r.Header {
			for _, v := range values {
				for _, word := range strings.Fields(v) {
					if strings.Contains(word, "key") {
						found = append(found, word)
					}
				}
			}
		}
		return found
	}
	for name := range providers {
		for _, custom := range []bool{false, true} {
			for _, explicit := range []bool{false, true} {
				cfg := Config{Provider: name, Model: "m", Getenv: env(vars)}
				if custom {
					cfg.BaseURL = "https://gateway.example.com/v1"
				}
				if explicit {
					cfg.APIKey = "explicit-key"
				}
				chat := &invWire{body: `{"choices":[{"message":{"content":"ok"}}],"content":[{"type":"text","text":"ok"}]}`}
				client := invClient(t, chat, cfg)
				if _, err := client.Text(context.Background(), "hi"); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				embed := &invWire{body: `{"data":[{"index":0,"embedding":[1]}]}`}
				client = invClient(t, embed, cfg)
				if _, err := client.Embed(context.Background(), "hi"); err != nil {
					t.Fatalf("%s embed: %v", name, err)
				}
				where := fmt.Sprintf("%s (custom endpoint: %v, explicit key: %v)", name, custom, explicit)
				for kind, r := range map[string]*http.Request{"completion": chat.sent[0], "embedding": embed.sent[0]} {
					host := r.URL.Host
					owner := name
					wantHost := hosts[name]
					if custom {
						wantHost = "gateway.example.com"
					}
					if kind == "embedding" && name == "anthropic" {
						owner, wantHost = "openai", "api.openai.com"
					}
					if host != wantHost || r.URL.Scheme != "https" {
						t.Errorf("%s %s went to %s", where, kind, r.URL)
					}
					keys := keysIn(r)
					for _, k := range keys {
						if k == "explicit-key" {
							if !explicit || (kind == "embedding" && name == "anthropic") {
								t.Errorf("%s %s to %s carries the explicit key", where, kind, host)
							}
							continue
						}
						if keyOf[k] != owner {
							t.Errorf("%s %s to %s carries %s", where, kind, host, k)
						}
						if host != hosts[owner] && !(owner == "anthropic" && custom) {
							t.Errorf("%s %s sent %s to %s", where, kind, k, host)
						}
					}
					wantKeys := 1
					if custom && !explicit && name != "anthropic" {
						wantKeys = 0
					}
					if len(keys) != wantKeys {
						t.Errorf("%s %s to %s carries %q", where, kind, host, keys)
					}
				}
			}
		}
	}
}

// Invariant: every status outside 2xx is an *APIError carrying the
// status and the provider's own message, and every 2xx is read as an
// answer. EXHAUSTIVE over every status 200..599 x both APIs.
func TestInvariant_EveryFailedStatusIsAnAPIError(t *testing.T) {
	for _, model := range []string{"anthropic/m", "openai/m"} {
		for status := 200; status <= 599; status++ {
			wire := &invWire{status: status, body: `{"error":{"type":"overloaded_error","message":"try later"},"choices":[{"message":{"content":"ok"}}],"content":[{"type":"text","text":"ok"}]}`}
			text, err := invClient(t, wire, Config{Model: model, APIKey: "k"}).Text(context.Background(), "hi")
			var apiErr *APIError
			if status <= 299 {
				if err != nil || text != "ok" {
					t.Fatalf("%s, status %d: %q, %v", model, status, text, err)
				}
				continue
			}
			provider, _, _ := strings.Cut(model, "/")
			if !errors.As(err, &apiErr) || apiErr.Status != status || apiErr.Provider != provider || apiErr.Message != "overloaded_error: try later" ||
				err.Error() != provider+": "+strconv.Itoa(status)+" overloaded_error: try later" {
				t.Fatalf("%s, status %d: %v", model, status, err)
			}
		}
	}
	for body, want := range map[string]string{
		`{"error":{"message":"plain"}}`: "plain", `  not json  `: "not json", ``: "", `{"error":"a string"}`: `{"error":"a string"}`, `{"error":{"message":""}}`: `{"error":{"message":""}}`,
	} {
		if got := errorMessage([]byte(body)); got != want {
			t.Errorf("errorMessage(%q) = %q, want %q", body, got, want)
		}
	}
}

// ── building a call ─────────────────────────────────────────────────────

// Invariant: building a call never changes the caller's messages or
// parts, merges the system prompt in order (Options first), names a
// missing role "user", and refuses an unknown role or a file with no
// type. EXHAUSTIVE over the listed cases.
func TestInvariant_BuildCallLeavesTheCallersMessagesAlone(t *testing.T) {
	client := invClient(t, &invWire{}, Config{Model: "openai/m", APIKey: "k"})
	parts := []Part{TextPart("look"), ImagePart([]byte{1, 2}, ""), FilePart([]byte{3}, "application/pdf")}
	messages := []Message{{Role: "system", Content: "second"}, {Content: "no role"}, {Role: "system", Content: "third"},
		{Role: "user", Parts: parts}, {Role: "assistant", Content: "reply"}}
	before := fmt.Sprintf("%+v", messages)
	call, err := client.buildCall("ignored", messages, Options{System: "first", MaxTokens: 9})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%+v", messages) != before || parts[1].MimeType != "" {
		t.Errorf("the caller's messages changed: %+v", messages)
	}
	if call.System != "first\n\nsecond\n\nthird" || len(call.Messages) != 3 || call.Messages[0].Role != "user" || call.Messages[0].Content != "no role" ||
		call.Messages[1].Parts[1].MimeType != "image/png" || call.Messages[2].Role != "assistant" || call.MaxTokens != 9 || call.Provider != "openai" || call.Model != "m" {
		t.Errorf("call %+v", call)
	}
	call, err = client.buildCall("just a prompt", nil, Options{})
	if err != nil || len(call.Messages) != 1 || call.Messages[0].withoutParts() != (Message{Role: "user", Content: "just a prompt"}).withoutParts() || len(call.Messages[0].Parts) != 0 || call.System != "" {
		t.Errorf("prompt only: %+v, %v", call, err)
	}
	for _, bad := range [][]Message{{{Role: "tool", Content: "x"}}, {{Role: "User", Content: "x"}}, {{Role: "user", Parts: []Part{FilePart([]byte{1}, "")}}}} {
		if call, err := client.buildCall("", bad, Options{}); err == nil {
			t.Errorf("%+v accepted: %+v", bad, call)
		}
	}
}

// withoutParts lets two Messages be compared with ==.
func (m Message) withoutParts() struct{ Role, Content string } {
	return struct{ Role, Content string }{m.Role, m.Content}
}

// ── structured output ───────────────────────────────────────────────────

// invBackend answers every call with one response.
type invBackend struct {
	respond func(*Call) *Response
	calls   []*Call
}

func (b *invBackend) Generate(_ context.Context, call *Call) (*Response, error) {
	b.calls = append(b.calls, call)
	return b.respond(call), nil
}
func (b *invBackend) Stream(ctx context.Context, call *Call, _ func(string) error) (*Response, error) {
	return b.Generate(ctx, call)
}

func invObject(t *testing.T, output string, out any) error {
	t.Helper()
	b := &invBackend{respond: func(call *Call) *Response {
		return &Response{StopReason: StopToolUse, Content: []Block{{Type: "toolCall", ToolName: call.Output.Name, Arguments: json.RawMessage(output)}}}
	}}
	c, err := New(Config{Model: "fake/m", Backend: b})
	if err != nil {
		t.Fatal(err)
	}
	return c.GenerateObject(context.Background(), ObjectRequest{Prompt: "extract"}, out)
}

type invInner struct {
	Label string  `json:"label"`
	Score float64 `json:"score"`
	On    bool
}

// invPlain uses every kind SchemaOf knows except the ones
// TestFixed_SchemaRejectsWhatGoMarshals lists.
type invPlain struct {
	Name    string             `json:"name"`
	Count   int                `json:"count"`
	Small   int8               `json:"small"`
	Big     uint32             `json:"big"`
	Ratio   float64            `json:"ratio"`
	Single  float32            `json:"single"`
	OK      bool               `json:"ok"`
	Tags    []string           `json:"tags"`
	Matrix  [][]int16          `json:"matrix"`
	Pair    [2]bool            `json:"pair"`
	Inner   invInner           `json:"inner"`
	Items   []invInner         `json:"items"`
	Scores  map[string]float64 `json:"scores"`
	Nested  map[string][]int   `json:"nested"`
	Maybe   string             `json:"maybe,omitempty"`
	Skipped string             `json:"-"`
	InvEmbedded
}

type InvEmbedded struct {
	Extra uint16 `json:"extra"`
}

// Invariant: the schema of a Go type accepts what encoding/json writes
// for a value of that type, and GenerateObject decodes that output back
// to the same value: for types built from strings, booleans, numbers,
// arrays, non-nil slices and maps, nested and embedded structs.
// PROPERTY over 2,000 values from testing/quick with a fixed seed.
func TestInvariant_SchemaAcceptsWhatGoMarshals(t *testing.T) {
	schema, err := SchemaOf(invPlain{})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseSchema(schema)
	if err != nil {
		t.Fatal(err)
	}
	check := func(v invPlain) bool {
		v.Skipped = ""
		if math.IsInf(v.Ratio, 0) || math.IsNaN(v.Ratio) {
			v.Ratio = 0
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %+v: %v", v, err)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		if problems := validate(parsed, value, ""); len(problems) > 0 {
			t.Errorf("the schema refuses %s: %v", raw, problems)
			return false
		}
		var back invPlain
		if err := invObject(t, string(raw), &back); err != nil {
			t.Errorf("GenerateObject refuses %s: %v", raw, err)
			return false
		}
		again, _ := json.Marshal(back)
		if !bytes.Equal(raw, again) {
			t.Errorf("decoded %s back as %s", raw, again)
			return false
		}
		return true
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 2000, Rand: mrand.New(mrand.NewSource(61))}); err != nil {
		t.Error(err)
	}
	if !check(invPlain{Tags: []string{}, Matrix: [][]int16{}, Items: []invInner{}, Scores: map[string]float64{}, Nested: map[string][]int{}}) {
		t.Error("the empty value")
	}
	when := struct {
		At time.Time `json:"at"`
	}{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if err := invObject(t, `{"at":"2026-01-02T03:04:05Z"}`, &when); err != nil || !when.At.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("a time: %v, %v", when.At, err)
	}
}

// Invariant: output that does not match the schema never reaches the
// caller's value: a missing or extra field, a wrong type, a value
// outside an enum, and a non-object are each refused with a message
// naming the field, and the value is left as it was. EXHAUSTIVE over the
// listed outputs.
func TestInvariant_MismatchedOutputIsRefusedAndNotDecoded(t *testing.T) {
	type ticket struct {
		Title    string   `json:"title"`
		Priority string   `json:"priority" enum:"low,high"`
		Votes    int      `json:"votes"`
		Labels   []string `json:"labels"`
		Note     *string  `json:"note"`
	}
	for output, want := range map[string]string{
		`{"priority":"low","votes":1,"labels":[]}`:                      "title: required",
		`{"title":"t","priority":"low","votes":1,"labels":[],"x":1}`:    "x: unexpected field",
		`{"title":7,"priority":"low","votes":1,"labels":[]}`:            "title: expected string, received number",
		`{"title":"t","priority":"urgent","votes":1,"labels":[]}`:       "priority: urgent is not one of [low high]",
		`{"title":"t","priority":"low","votes":1.5,"labels":[]}`:        "votes: expected integer, received number",
		`{"title":"t","priority":"low","votes":"1","labels":[]}`:        "votes: expected integer, received string",
		`{"title":"t","priority":"low","votes":1,"labels":["a",2]}`:     "labels[1]: expected string, received number",
		`{"title":"t","priority":"low","votes":1,"labels":{}}`:          "labels: expected array, received object",
		`{"title":"t","priority":"low","votes":1,"labels":[],"note":5}`: "note: expected string, received number",
		`["title"]`: "expected object, received array",
		`"title"`:   "expected object, received string",
		`null`:      "expected object, received null",
		`{"title":"t","priority":"low","votes":true,"labels":[]}`: "votes: expected integer, received boolean",
		`{"title":null,"priority":"low","votes":1,"labels":[]}`:   "title: expected string, received null",
	} {
		out := ticket{Title: "untouched"}
		err := invObject(t, output, &out)
		if err == nil || err.Error() != "AI output failed schema validation: "+want {
			t.Errorf("output %s: %v, want %q", output, err, want)
		}
		if out.Title != "untouched" || out.Votes != 0 || out.Labels != nil {
			t.Errorf("output %s was decoded into the value: %+v", output, out)
		}
	}
	var out ticket
	if err := invObject(t, `{"title":"t","priority":"high","votes":-3,"labels":["a"]}`, &out); err != nil || out.Title != "t" || out.Votes != -3 || out.Note != nil {
		t.Errorf("a matching output: %+v, %v", out, err)
	}
	if err := invObject(t, `{"title":"t"`, &out); err == nil || !strings.HasPrefix(err.Error(), "AI output is not JSON: ") {
		t.Errorf("truncated output: %v", err)
	}
}

// Fixed; this did not hold: SchemaOf and encoding/json disagree about what a Go
// type looks like as JSON, so the schema of a type refuses what
// marshalling a value of that type writes (a test fake that answers with
// a marshalled struct fails validation): a nil slice, map or pointer is
// null; a []byte is a base64 string, not an array of integers; an int64
// or uint64 near its maximum fails the integer check's float round
// trip; a `json:",string"` field is a string.
func TestFixed_SchemaRefusesWhatGoMarshals(t *testing.T) {
	for name, v := range map[string]any{
		"a nil pointer":      &struct{ Note *string }{},
		"a byte slice":       &struct{ Data []byte }{Data: []byte{1, 2, 3}},
		"a named byte slice": &struct{ Data json.RawMessage }{Data: json.RawMessage(`{"a":1}`)},
		"a named bytes type": &struct{ Data invBlob }{Data: invBlob{1, 2, 3}},
		"the largest int64":  &struct{ N int64 }{N: math.MaxInt64},
		"the largest uint64": &struct{ N uint64 }{N: math.MaxUint64},
		"a json.Number":      &struct{ N json.Number }{N: "12"},
		"a ,string field": &struct {
			N int `json:",string"`
		}{N: 12},
	} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out := reflect.New(reflect.TypeOf(v).Elem()).Interface()
		if err := invObject(t, string(raw), out); err != nil {
			t.Errorf("%s marshals as %s: %v", name, raw, err)
		}
	}
}

// A known difference, kept: a nil slice or map marshals as null, and
// the schema of the type says array or object. The schema is what the
// model is asked for, and a list that is null is not what a caller who
// declares []string asks for, so it stays refused. A fake that answers
// with a marshalled struct sets the field (an empty slice) or tags it
// omitempty.
func TestKnownDifference_SchemaRefusesNullForASliceOrMap(t *testing.T) {
	for v, want := range map[any]string{
		&struct{ Tags []string }{}:         "AI output failed schema validation: Tags: expected array, received null",
		&struct{ Scores map[string]int }{}: "AI output failed schema validation: Scores: expected object, received null",
	} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out := reflect.New(reflect.TypeOf(v).Elem()).Interface()
		if err := invObject(t, string(raw), out); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", raw, err, want)
		}
	}
}

// Fixed; this did not hold: output the schema accepts can still fail to decode,
// with encoding/json's own error instead of a validation message: JSON
// Schema (and the validator here) counts 2.0 and 1e2 as integers, and
// does not know a field's width or sign.
func TestFixed_ValidatedOutputDoesNotDecode(t *testing.T) {
	type counts struct {
		Count int  `json:"count"`
		Small int8 `json:"small"`
		Size  uint `json:"size"`
	}
	for _, output := range []string{
		`{"count":2.0,"small":1,"size":1}`,
		`{"count":1e2,"small":1,"size":1}`,
		`{"count":1,"small":300,"size":1}`,
		`{"count":1,"small":1,"size":-1}`,
	} {
		var out counts
		if err := invObject(t, output, &out); err == nil || !strings.HasPrefix(err.Error(), "AI output failed schema validation") {
			t.Errorf("output %s: %v, want a schema validation error", output, err)
		}
	}
}

// Invariant: the structured output is the named tool call, else the
// first tool call, else the text when it is JSON (a ```json fence
// removed), else nothing. EXHAUSTIVE over the listed responses.
func TestInvariant_StructuredOutputPrecedence(t *testing.T) {
	tool := func(name, args string) Block {
		return Block{Type: "toolCall", ToolName: name, Arguments: json.RawMessage(args)}
	}
	text := func(s string) Block { return Block{Type: "text", Text: s} }
	for _, c := range []struct {
		name    string
		content []Block
		want    string
	}{
		{"the named call wins over an earlier one", []Block{tool("other", `{"a":1}`), tool("extract_data", `{"a":2}`)}, `{"a":2}`},
		{"the first call when none is named", []Block{text(`{"a":0}`), tool("x", `{"a":1}`), tool("y", `{"a":2}`)}, `{"a":1}`},
		{"JSON text", []Block{text(`  {"a":3}  `)}, `{"a":3}`},
		{"fenced JSON text", []Block{text("```json\n{\"a\":4}\n```")}, `{"a":4}`},
		{"text in pieces", []Block{text(`{"a":`), {Type: "thinking", Text: "hm"}, text(`5}`)}, `{"a":5}`},
		{"prose", []Block{text("Here you go: {\"a\":6}")}, ""},
		{"nothing", nil, ""},
		{"only thinking", []Block{{Type: "thinking", Text: `{"a":7}`}}, ""},
	} {
		if got := string(structuredOutput(&Response{Content: c.content}, "extract_data")); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Fixed; this did not hold: Embed promises one vector per text, but trusts the
// provider's "index" fields: a reply with fewer entries, or with no
// index (every entry reads as index 0), returns nil vectors and no
// error, and the caller stores an empty embedding.
func TestFixed_EmbedReturnsMissingVectors(t *testing.T) {
	for name, body := range map[string]string{
		"one entry for two texts": `{"data":[{"index":0,"embedding":[0.1,0.2]}]}`,
		"entries with no index":   `{"data":[{"embedding":[0.1,0.2]},{"embedding":[0.3,0.4]}]}`,
		"an index out of range":   `{"data":[{"index":0,"embedding":[0.1,0.2]},{"index":2,"embedding":[0.3,0.4]}]}`,
	} {
		vectors, err := invClient(t, &invWire{body: body}, Config{Model: "openai/m", APIKey: "k"}).Embed(context.Background(), "first", "second")
		if err != nil {
			continue
		}
		for i, v := range vectors {
			if len(v) == 0 {
				t.Errorf("%s: no error, and text %d has no vector: %v", name, i, vectors)
			}
		}
	}
}

// Invariant: Embed returns the vectors in the order of the texts,
// whatever order the provider lists them in. PROPERTY over 200 seeded
// shuffles of 1..6 texts.
func TestInvariant_EmbedOrderFollowsTheTexts(t *testing.T) {
	rng := rand.New(rand.NewPCG(63, 64))
	for i := 0; i < 200; i++ {
		n := 1 + rng.IntN(6)
		texts := make([]string, n)
		entries := make([]string, n)
		for j, at := range rng.Perm(n) {
			texts[j] = "t" + strconv.Itoa(j)
			entries[at] = fmt.Sprintf(`{"index":%d,"embedding":[%d,0.5]}`, j, j)
		}
		wire := &invWire{body: `{"data":[` + strings.Join(entries, ",") + `]}`}
		vectors, err := invClient(t, wire, Config{Model: "openai/m", APIKey: "k"}).Embed(context.Background(), texts...)
		if err != nil || len(vectors) != n {
			t.Fatalf("%d texts: %v, %v", n, vectors, err)
		}
		for j, v := range vectors {
			if len(v) != 2 || v[0] != float64(j) || v[1] != 0.5 {
				t.Fatalf("text %d got vector %v (reply %s)", j, v, wire.body)
			}
		}
	}
}

// invBlob is a []byte under another name: base64 in JSON all the same.
type invBlob []byte
