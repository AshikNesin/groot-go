package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"
)

// Implicit invariants of the package, each proved or refuted. The level
// is named on every test:
//
//	EXHAUSTIVE  the whole (finite, stated) domain is enumerated: a proof for it
//	PROPERTY    generated inputs (fixed seed) or a fuzz target: evidence only
//
// Tests named TestFixed_* are invariants that did not hold when they were
// written: each is the minimal input, and the code is fixed.

// ── Helpers ──────────────────────────────────────────────────────────

func mustDecode(t testing.TB, raw string) any {
	t.Helper()
	v, err := decodeJSON([]byte(raw))
	if err != nil {
		t.Fatalf("decodeJSON(%s): %v", raw, err)
	}
	return v
}

// bareService is the endpoint without its database: serveMCP, the
// classifier and the tools need none.
func bareService(reject bool) *Service {
	s := &Service{opt: Options{ServerName: "groot", ServerVersion: "1.0.0", RejectLegacyClients: reject}}
	s.AddTool(Tool{
		Name: "echo",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer","minimum":0,"maximum":9},` +
			`"x":{"type":"number"},"s":{"type":"string","minLength":1,"maxLength":4},"k":{"type":"string","enum":["a","b"]},` +
			`"l":{"type":"array","items":{"type":"boolean"},"maxItems":3},"o":{"type":"object","properties":{"z":{"type":["string","null"]}},"required":["z"]}},` +
			`"required":["n"],"additionalProperties":false}`),
		Handler: func(_ context.Context, _ Caller, args json.RawMessage) (any, error) { return args, nil },
	})
	s.AddTool(Tool{Name: "note", Handler: func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		return "ok", Notify(ctx, "notifications/progress", obj{{"progress", 1}})
	}})
	return s
}

// serve runs serveMCP on a request whose context is already done, so a
// subscriptions/listen stream ends at once.
func serve(s *Service, method string, hdr http.Header, body []byte) *httptest.ResponseRecorder {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(method, "/mcp", bytes.NewReader(body)).WithContext(ctx)
	req.Header = hdr
	rec := httptest.NewRecorder()
	s.serveMCP(rec, req, Caller{Via: "api_key"})
	return rec
}

// walk calls f on every value inside v.
func walk(v any, f func(any)) {
	f(v)
	switch x := v.(type) {
	case obj:
		for _, m := range x {
			walk(m.v, f)
		}
	case []any:
		for _, e := range x {
			walk(e, f)
		}
	}
}

// ── wire.go ──────────────────────────────────────────────────────────

// Invariant (PROPERTY, fuzz): decodeJSON never panics, accepts only valid
// JSON, yields only the six decoded types, and encode of what it yields
// is one line of valid JSON that decodes and encodes to itself.
func FuzzDecodeEncode(f *testing.F) {
	for _, s := range []string{`null`, `true`, `"a\n\u2028\u0000"`, `-0`, `1e21`, `1.5e-7`, `1e999`, `9007199254740993`,
		`{"a":1,"b":[1,{"c":null}],"a":2}`, `[[],{}]`, `{"2":1,"b":2,"1":3}`, `"\ud800"`, `"\ud83d\ude00"`, `[1,]`, `{"a" 1}`, `{`, ``, ` 1 `, "\xff"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		v, err := decodeJSON(raw)
		if err != nil {
			if len(raw) < 1000 && json.Valid(raw) {
				t.Fatalf("decodeJSON refuses valid JSON %q: %v", raw, err)
			}
			return
		}
		if !json.Valid(raw) {
			t.Fatalf("decodeJSON accepts invalid JSON %q", raw)
		}
		walk(v, func(x any) {
			if jsonType(x, true) == "unknown" {
				t.Fatalf("decoded a %T from %q", x, raw)
			}
		})
		enc := encode(v)
		if !json.Valid(enc) || !utf8.Valid(enc) {
			t.Fatalf("encode(%q) = %q: not valid JSON", raw, enc)
		}
		for _, c := range enc {
			if c < 0x20 {
				t.Fatalf("encode(%q) = %q: a raw control byte would break the SSE data line", raw, enc)
			}
		}
		again, err := decodeJSON(enc)
		if err != nil || string(encode(again)) != string(enc) {
			t.Fatalf("encode is not a fixpoint: %q → %q → %q (%v)", raw, enc, encode(again), err)
		}
	})
}

// Invariant (EXHAUSTIVE over the listed values, which are JavaScript's own
// output for JSON.stringify): numbers print as JavaScript prints them.
func TestInvariant_NumbersPrintLikeJavaScript(t *testing.T) {
	cases := []struct{ in, want string }{
		{`1e21`, `1e+21`}, {`1e-8`, `1e-8`}, {`1.5e-8`, `1.5e-8`}, {`0.00000123`, `0.00000123`}, {`123456789012345680000`, `123456789012345680000`},
		{`0.000001`, `0.000001`}, {`-0`, `0`}, {`5e-324`, `5e-324`}, {`1.7976931348623157e308`, `1.7976931348623157e+308`},
		{`9007199254740993`, `9007199254740992`}, {`1e999`, `null`}, {`100`, `100`}, {`1.0`, `1`}, {`0.30000000000000004`, `0.30000000000000004`},
		{`1E2`, `100`}, {`-1e-400`, `0`},
	}
	for _, c := range cases {
		if got := string(encode(mustDecode(t, c.in))); got != c.want {
			t.Errorf("encode(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}

// Invariant (PROPERTY): a finite number survives jsNumber: parsing what
// it prints gives the same float64.
func TestInvariant_NumberRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 20000; i++ {
		f := math.Float64frombits(r.Uint64())
		if math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		s := jsNumber(f)
		back, err := strconv.ParseFloat(s, 64)
		if err != nil || back != f {
			t.Fatalf("jsNumber(%v) = %s, parses to %v (%v)", f, s, back, err)
		}
		if strings.ContainsAny(s, "E") || strings.Contains(s, "e+0") || strings.Contains(s, "e-0") {
			t.Fatalf("jsNumber(%v) = %s: not JavaScript's exponent form", f, s)
		}
	}
}

// Invariant (PROPERTY): a string survives encode: encoding/json reads
// back exactly the (valid UTF-8) string that was written.
func TestInvariant_StringRoundTrip(t *testing.T) {
	prop := func(s string) bool {
		s = strings.ToValidUTF8(s, "?")
		var back string
		return json.Unmarshal(encode(s), &back) == nil && back == s
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 2000, Rand: nil}); err != nil {
		t.Fatal(err)
	}
}

// Invariant (EXHAUSTIVE over the listed documents; JSON.parse's own
// output): a repeated key keeps its first position and its last value,
// at every depth.
func TestInvariant_RepeatedKeys(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"a":1,"b":2,"a":3}`, `{"a":3,"b":2}`},
		{`{"a":{"b":[1,2,{"c":null}]},"a":2,"x":"\u00e9\n"}`, `{"a":2,"x":"é\n"}`},
		{`{"o":{"k":1,"k":2,"j":0,"k":3}}`, `{"o":{"k":3,"j":0}}`},
		{`{"__proto__":1,"a":2}`, `{"__proto__":1,"a":2}`},
	}
	for _, c := range cases {
		if got := string(encode(mustDecode(t, c.in))); got != c.want {
			t.Errorf("%s → %s, want %s", c.in, got, c.want)
		}
	}
}

// Invariant (EXHAUSTIVE at the boundary): nesting is bounded, so the
// recursive decoder and encoder cannot run the stack out: a body nested
// deeper than 10000 is a parse error, not a crash.
func TestInvariant_NestingIsBounded(t *testing.T) {
	nest := func(n int) []byte { return []byte(strings.Repeat("[", n) + strings.Repeat("]", n)) }
	if _, err := decodeJSON(nest(10000)); err != nil {
		t.Fatalf("depth 10000: %v", err)
	}
	if _, err := decodeJSON([]byte(strings.Repeat("[", 10000) + "1" + strings.Repeat("]", 10000))); err != nil {
		t.Fatalf("a number at depth 10000: %v", err)
	}
	if _, err := decodeJSON(nest(10001)); err == nil {
		t.Fatal("depth 10001 was decoded")
	}
	rec := serve(bareService(false), "POST", http.Header{"Content-Type": {"application/json"}, "Accept": {accept}},
		[]byte(strings.Repeat("[", maxBodyBytes)))
	if rec.Code != 400 || rec.Body.String() != `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error: Invalid JSON"},"id":null}` {
		t.Fatalf("4 MiB of [ = %d %s", rec.Code, rec.Body)
	}
}

// ── classify.go ──────────────────────────────────────────────────────

// classifyDomain is every JSON-RPC-shaped body built from the listed
// alternatives for each member, plus the non-object bodies.
func classifyDomain() []string {
	const valid = `{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	jsonrpc := []string{``, `"jsonrpc":"2.0"`, `"jsonrpc":"1.0"`}
	id := []string{``, `"id":1`, `"id":"a"`, `"id":null`, `"id":1.5`}
	method := []string{``, `"method":"ping"`, `"method":"initialize"`, `"method":"tools/call"`, `"method":5`}
	params := []string{``, `"params":{}`, `"params":[]`, `"params":{"_meta":5}`, `"params":{"_meta":{}}`,
		`"params":{"_meta":` + valid + `}`,
		`"params":{"name":"echo","_meta":` + valid + `}`,
		`"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-06-18","io.modelcontextprotocol/clientCapabilities":{}}}`,
		`"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2099-01-01","io.modelcontextprotocol/clientCapabilities":{}}}`,
		`"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":7}}`,
		`"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`,
		`"params":{"_meta":{"progressToken":true}}`}
	extra := []string{``, `"result":{}`, `"error":{"code":1,"message":"x"}`, `"x":1`}
	var out []string
	for _, j := range jsonrpc {
		for _, i := range id {
			for _, m := range method {
				for _, p := range params {
					for _, x := range extra {
						var parts []string
						for _, s := range []string{j, i, m, p, x} {
							if s != "" {
								parts = append(parts, s)
							}
						}
						out = append(out, "{"+strings.Join(parts, ",")+"}")
					}
				}
			}
		}
	}
	return append(out, `null`, `1`, `"x"`, `true`, `[]`, `[1]`, `[{"jsonrpc":"2.0","method":"ping"}]`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":1,"result":{}}]`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":`+valid+`}}]`,
		`[{"jsonrpc":"2.0","method":"ping"},5]`)
}

// Invariant (EXHAUSTIVE over classifyDomain × 4 version headers × 3
// Mcp-Method headers × POST/GET, 86640 inputs): the classifier is total
// and its outcomes are disjoint: exactly one of legacy, modern, reject;
// the four JSON-RPC guards are mutually exclusive; a body no guard takes
// is rejected; a modern request carries a valid envelope; the strict leg
// drops only notifications; nothing panics.
func TestInvariant_ClassifierIsTotalAndDisjoint(t *testing.T) {
	versions := []string{"", "2026-07-28", "2025-06-18", "zzz"}
	methods := []string{"", "ping", "other"}
	counts := map[string]int{}
	n := 0
	for _, raw := range classifyDomain() {
		body := mustDecode(t, raw)
		guards := 0
		for _, g := range []func(any) bool{isJSONRPCRequest, isJSONRPCNotification, isJSONRPCResultResponse, isJSONRPCErrorResponse} {
			if g(body) {
				guards++
			}
		}
		if guards > 1 {
			t.Fatalf("%s: %d guards take it", raw, guards)
		}
		for _, httpMethod := range []string{"POST", "GET"} {
			for _, v := range versions {
				for _, m := range methods {
					n++
					in := inbound{httpMethod: httpMethod, body: body, version: v, hasVersion: v != "", method: m, hasMethod: m != ""}
					r := classify(in)
					outcomes := 0
					for _, b := range []bool{r.legacy, r.modern, r.reject != nil} {
						if b {
							outcomes++
						}
					}
					if outcomes != 1 {
						t.Fatalf("%s %s v=%q m=%q: %d outcomes", httpMethod, raw, v, m, outcomes)
					}
					switch {
					case r.legacy:
						counts["legacy:"+r.reason]++
						if strict := strictRejection(r); (strict == nil) != (r.reason == "notification") {
							t.Fatalf("%s: strictRejection(%s) = %v", raw, r.reason, strict)
						}
						if httpMethod == "POST" && guards == 0 && !isArray(body) {
							t.Fatalf("%s: no guard takes it, yet it is legacy (%s)", raw, r.reason)
						}
					case r.modern:
						counts["modern"]++
						if !r.hasRev || r.msg.raw == nil || r.isNotif != !r.msg.raw.has("id") {
							t.Fatalf("%s: modern route %+v", raw, r)
						}
						if !r.isNotif {
							if issues := validateEnvelope(metaOf(r.msg.params)); len(issues) > 0 {
								t.Fatalf("%s: a modern request with envelope issues %v", raw, issues)
							}
						}
						_ = validateStandardHeaders(in, r)
					default:
						counts["reject:"+strconv.Itoa(r.reject.err.Code)]++
						if r.reject.status != 400 || r.reject.err.Message == "" {
							t.Fatalf("%s: rejection %d %+v", raw, r.reject.status, r.reject.err)
						}
					}
				}
			}
		}
	}
	// The census pins the partition: a change to any rung moves a count.
	want := map[string]int{"legacy:http-method": 43320, "legacy:batch": 24, "legacy:response": 60, "legacy:initialize": 72,
		"legacy:no-claim": 72, "legacy:notification": 54, "modern": 122, "reject:-32600": 42264, "reject:-32602": 204, "reject:-32020": 448}
	if n != 86640 || fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Fatalf("inputs = %d, census = %v, want %v", n, counts, want)
	}
}

// Invariant (EXHAUSTIVE over methods × tools visible or not × era): the
// legacy leg's hasHandler agrees with answer: a method is answered "early"
// with Method not found exactly when hasHandler is false.
func TestInvariant_HasHandlerAgreesWithAnswer(t *testing.T) {
	withTools, noTools := bareService(false), &Service{opt: Options{ServerName: "groot", ServerVersion: "1.0.0"}}
	for _, s := range []*Service{withTools, noTools} {
		for _, method := range []string{"initialize", "ping", "server/discover", "tools/list", "tools/call", "subscriptions/listen",
			"prompts/list", "resources/list", "notifications/initialized", "", "TOOLS/LIST"} {
			m := message{id: json.Number("1"), method: method, params: obj{}}
			rep := s.answer(context.Background(), Caller{}, m, false)
			if rep.early == s.hasHandler(Caller{}, method) {
				t.Errorf("tools=%d %q: early=%v hasHandler=%v", len(s.tools), method, rep.early, s.hasHandler(Caller{}, method))
			}
			if (rep.err == nil) == (rep.result == nil) {
				t.Errorf("%q: a reply is a result or an error, got %+v", method, rep)
			}
		}
	}
}

// Invariant (EXHAUSTIVE over the supported list and four strangers):
// initialize only ever negotiates a 2025-era version: the client's when
// listed, else the newest.
func TestInvariant_InitializeNegotiatesLegacyOnly(t *testing.T) {
	want := map[string]string{"2025-11-25": "2025-11-25", "2025-06-18": "2025-06-18", "2025-03-26": "2025-03-26",
		"2024-11-05": "2024-11-05", "2024-10-07": "2024-10-07", "2026-07-28": "2025-11-25", "2099-01-01": "2025-11-25",
		"": "2025-11-25", "1999-01-01": "2025-11-25"}
	s := bareService(false)
	for asked, expect := range want {
		params := obj{{"protocolVersion", asked}, {"capabilities", obj{}}, {"clientInfo", obj{{"name", "c"}, {"version", "1"}}}}
		rep := s.initialize(Caller{}, params)
		if got, _ := rep.result.get("protocolVersion"); got != expect {
			t.Errorf("initialize(%q) negotiates %v, want %s", asked, got, expect)
		}
	}
}

// Invariant (PROPERTY + literals): the Mcp-Name Base64 sentinel round
// trips any UTF-8 string, and a value without the sentinel is itself.
func TestInvariant_ParamValueRoundTrip(t *testing.T) {
	prop := func(s string) bool {
		s = strings.ToValidUTF8(s, "?")
		got, ok := decodeParamValue("=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?=")
		plain, okPlain := decodeParamValue("x" + s)
		return ok && got == s && okPlain && plain == "x"+s
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in, want string
		ok       bool
	}{{"=?base64?aGk=?=", "hi", true}, {"=?base64?aGk?=", "", false}, {"=?base64?/w==?=", "", false},
		{"=?base64?a Gk=?=", "", false}, {"=?base64??=", "", true}, {"=?BASE64?aGk=?=", "=?BASE64?aGk=?=", true}}
	for _, c := range cases {
		if got, ok := decodeParamValue(c.in); got != c.want || ok != c.ok {
			t.Errorf("decodeParamValue(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// Invariant (PROPERTY, fuzz): the header parsers never panic, and a
// Content-Type taken as JSON names application/json.
func FuzzHeaderParsers(f *testing.F) {
	for _, s := range []string{"application/json", "application/json; charset=utf-8", "APPLICATION/JSON;", "text/plain, application/json",
		"application/json;a=\"\\\"\"", "İ/json;", ";", "", "=?base64?=", "=?base64?aGk=?=", "=?base64?\xff?="} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, h string) {
		if isJSONContentType(h) && !strings.Contains(strings.ToLower(h), "application/json") {
			t.Fatalf("isJSONContentType(%q)", h)
		}
		if got, ok := decodeParamValue(h); ok && !strings.HasPrefix(h, "=?base64?") && got != h {
			t.Fatalf("decodeParamValue(%q) = %q", h, got)
		} else if ok && got != h && !utf8.ValidString(got) {
			t.Fatalf("decodeParamValue(%q) = %q: not UTF-8", h, got)
		}
	})
}

// overflows reports a number outside float64 (see
// TestFixed_OverflowingNumberReachesHandlerAsNull).
func overflows(v any) bool {
	found := false
	walk(v, func(x any) {
		if n, ok := x.(json.Number); ok {
			if _, err := n.Float64(); err != nil {
				found = true
			}
		}
	})
	return found
}

// Invariant (PROPERTY, fuzz): whatever is posted, the endpoint answers
// without panicking, deterministically, with a known status, and with a
// well-formed answer: a JSON-RPC object, or SSE frames of one JSON line
// each; and a tool only ever runs with arguments its schema accepts.
func FuzzEndpoint(f *testing.F) {
	const env = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	seeds := []struct {
		body, version, method, name string
		flags                       byte
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{` + env + `,"name":"echo","arguments":{"n":1,"s":"ab","l":[true],"o":{"z":null}}}}`, "2026-07-28", "tools/call", "echo", 7},
		{`{"jsonrpc":"2.0","id":"n","method":"tools/call","params":{` + env + `,"name":"note"}}`, "2026-07-28", "tools/call", "note", 7},
		{`{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{` + env + `,"notifications":{"toolsListChanged":true}}}`, "2026-07-28", "subscriptions/listen", "", 3},
		{`{"jsonrpc":"2.0","id":3,"method":"server/discover","params":{` + env + `}}`, "2026-07-28", "server/discover", "", 3},
		{`{"jsonrpc":"2.0","id":4,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`, "", "", "", 0},
		{`[{"jsonrpc":"2.0","id":5,"method":"tools/list"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":6,"method":"nope"}]`, "2025-06-18", "", "", 1},
		{`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{"n":1e999,"zz":1}}}`, "", "", "", 0},
		{`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{` + env + `}}`, "2026-07-28", "x", "=?base64?aGk=?=", 15},
		{`{"jsonrpc":"2.0","id":8,"result":{}}`, "", "", "", 8},
		{"\xef\xbb\xbf{", "zzz", "", "", 1},
	}
	for _, s := range seeds {
		f.Add([]byte(s.body), s.version, s.method, s.name, s.flags)
	}
	statuses := map[int]bool{200: true, 202: true, 400: true, 404: true, 405: true, 406: true, 413: true, 415: true}
	f.Fuzz(func(t *testing.T, body []byte, version, method, name string, flags byte) {
		run := func() *httptest.ResponseRecorder {
			s := bareService(flags&8 != 0)
			schema := s.tools[0].input
			s.tools[0].Handler = func(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
				v, err := decodeJSON(args)
				if err != nil {
					t.Fatalf("a tool got arguments that are not JSON: %q", args)
				}
				if issues := validateSchema(v, schema); len(issues) > 0 {
					if sent, err := decodeJSON(trimBOM(body)); err != nil || !overflows(sent) {
						t.Fatalf("a tool ran with arguments its schema refuses: %s: %s", args, joinIssues(issues))
					}
				}
				return args, nil
			}
			hdr := http.Header{"Content-Type": {"application/json"}}
			if flags&16 == 0 {
				hdr["Accept"] = []string{accept}
			}
			if flags&1 != 0 {
				hdr["Mcp-Protocol-Version"] = []string{version}
			}
			if flags&2 != 0 {
				hdr["Mcp-Method"] = []string{method}
			}
			if flags&4 != 0 {
				hdr["Mcp-Name"] = []string{name}
			}
			return serve(s, "POST", hdr, body)
		}
		rec := run()
		if again := run(); again.Code != rec.Code || again.Body.String() != rec.Body.String() {
			t.Fatalf("not deterministic: %d %q, then %d %q", rec.Code, rec.Body, again.Code, again.Body)
		}
		if !statuses[rec.Code] {
			t.Fatalf("status %d", rec.Code)
		}
		out := rec.Body.String()
		message := func(raw string) {
			v, err := decodeJSON([]byte(raw))
			o, ok := v.(obj)
			if j, _ := o.get("jsonrpc"); err != nil || !ok || j != "2.0" {
				t.Fatalf("answer %q is not a JSON-RPC message", raw)
			}
			if !o.has("method") && (!o.has("id") || o.has("result") == o.has("error")) {
				t.Fatalf("answer %q is not one response", raw)
			}
		}
		switch ct := rec.Header().Get("Content-Type"); {
		case rec.Code == 202:
			if out != "" {
				t.Fatalf("202 with a body %q", out)
			}
		case ct == "application/json":
			message(out)
		case ct == "text/event-stream" && rec.Code == 200:
			if !strings.HasSuffix(out, "\n\n") {
				t.Fatalf("SSE answer %q does not end a frame", out)
			}
			frames := strings.Split(strings.TrimSuffix(out, "\n\n"), "\n\n")
			for i, fr := range frames {
				data, ok := strings.CutPrefix(fr, "event: message\ndata: ")
				if !ok || strings.ContainsAny(data, "\r\n") {
					t.Fatalf("SSE frame %q", fr)
				}
				message(data)
				// A listen stream whose client is gone (serve's context) ends on its acknowledgement.
				listen := strings.Contains(frames[0], `"notifications/subscriptions/acknowledged"`)
				if v, _ := decodeJSON([]byte(data)); i == len(frames)-1 && v.(obj).has("method") && !listen {
					t.Fatalf("SSE answer %q ends on a notification", out)
				}
			}
		default:
			t.Fatalf("status %d with Content-Type %q and body %q", rec.Code, ct, out)
		}
	})
}

// ── jsonschema.go ────────────────────────────────────────────────────

// genSchema returns a random schema within the checked keywords and a
// value built to satisfy it.
func genSchema(r *rand.Rand, depth int) (obj, any) {
	num := func(f float64) json.Number { return json.Number(strconv.FormatFloat(f, 'f', -1, 64)) }
	kind := r.IntN(9)
	if depth == 0 && kind >= 6 {
		kind = r.IntN(6)
	}
	switch kind {
	case 0:
		n := r.IntN(6)
		s := strings.Repeat("é", n)
		return obj{{"type", "string"}, {"minLength", num(float64(n))}, {"maxLength", num(float64(n + r.IntN(3)))}, {"pattern", "^é*$"}}, s
	case 1:
		lo := float64(r.IntN(20) - 10)
		return obj{{"type", "integer"}, {"minimum", num(lo)}, {"maximum", num(lo + 5)}, {"multipleOf", num(1)}}, num(lo + float64(r.IntN(6)))
	case 2:
		lo := float64(r.IntN(20)-10) / 2
		return obj{{"type", "number"}, {"exclusiveMinimum", num(lo)}, {"exclusiveMaximum", num(lo + 2)}}, num(lo + 0.5 + float64(r.IntN(2)))
	case 3:
		return obj{{"type", "boolean"}}, r.IntN(2) == 0
	case 4:
		list := []any{"a", num(1), true, nil, "b"}
		if r.IntN(2) == 0 {
			c := list[r.IntN(len(list))]
			return obj{{"const", c}}, c
		}
		return obj{{"enum", list}}, list[r.IntN(len(list))]
	case 5:
		s, v := genSchema(r, 0)
		if t, ok := s.get("type"); ok && isString(t) {
			s = s.set("type", []any{t, "null"})
			if r.IntN(2) == 0 {
				v = nil
			}
		}
		return s, v
	case 6:
		items, _ := genSchema(r, depth-1)
		n := r.IntN(4)
		vals := []any{}
		for i := 0; i < n; i++ {
			// A fresh value of the same schema: regenerate until shapes agree.
			vals = append(vals, genValue(r, items))
		}
		return obj{{"type", "array"}, {"items", items}, {"minItems", num(float64(n))}, {"maxItems", num(float64(n + 1))}}, vals
	case 7:
		props, required, val := obj{}, []any{}, obj{}
		for i, n := 0, r.IntN(4); i < n; i++ {
			k := string(rune('a' + i))
			s, v := genSchema(r, depth-1)
			props = append(props, member{k, s})
			if r.IntN(2) == 0 {
				required = append(required, k)
				val = append(val, member{k, v})
			} else if r.IntN(2) == 0 {
				val = append(val, member{k, v})
			}
		}
		return obj{{"type", "object"}, {"properties", props}, {"required", required}, {"additionalProperties", false}}, val
	default:
		a, _ := genSchema(r, depth-1)
		b, v := genSchema(r, depth-1)
		return obj{{"anyOf", []any{a, b}}}, v
	}
}

// genValue is a value for a schema genSchema made.
func genValue(r *rand.Rand, schema obj) any {
	f := func(k string) float64 { n, _ := num(schema, k); return n }
	n := func(x float64) json.Number { return json.Number(strconv.FormatFloat(x, 'f', -1, 64)) }
	if c, ok := schema.get("const"); ok {
		return c
	}
	if e, ok := schema.get("enum"); ok {
		return e.([]any)[r.IntN(len(e.([]any)))]
	}
	if a, ok := schema.get("anyOf"); ok {
		return genValue(r, a.([]any)[r.IntN(2)].(obj))
	}
	types := schemaTypes(schema)
	if len(types) == 2 && r.IntN(3) == 0 {
		return nil
	}
	switch types[0] {
	case "string":
		return strings.Repeat("é", int(f("minLength")))
	case "integer":
		return n(f("minimum") + float64(r.IntN(6)))
	case "number":
		return n(f("exclusiveMinimum") + 0.5)
	case "boolean":
		return r.IntN(2) == 0
	case "array":
		items, _ := schema.get("items")
		vals := []any{}
		for i := 0; i < int(f("minItems")); i++ {
			vals = append(vals, genValue(r, items.(obj)))
		}
		return vals
	default:
		props, _ := schema.get("properties")
		val := obj{}
		for _, p := range props.(obj) {
			val = append(val, member{p.k, genValue(r, p.v.(obj))})
		}
		return val
	}
}

// Invariant (PROPERTY, 3000 generated schemas, fixed seed): a value built
// to satisfy a schema validates, also after a trip over the wire; the
// verdict is deterministic; and a value of another type is refused with
// zod's invalid_type message.
func TestInvariant_GeneratedValuesValidate(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	for i := 0; i < 3000; i++ {
		schema, value := genSchema(r, 3)
		if issues := validateSchema(value, schema); len(issues) > 0 {
			t.Fatalf("schema %s refuses %s: %s", encode(schema), encode(value), joinIssues(issues))
		}
		ws, wv := mustDecode(t, string(encode(schema))).(obj), mustDecode(t, string(encode(value)))
		if issues := validateSchema(wv, ws); len(issues) > 0 {
			t.Fatalf("after the wire, schema %s refuses %s: %s", encode(ws), encode(wv), joinIssues(issues))
		}
		types := schemaTypes(schema)
		if len(types) != 1 {
			continue
		}
		var wrong any = "wrong"
		if types[0] == "string" {
			wrong = json.Number("1")
		}
		first, second := joinIssues(validateSchema(wrong, schema)), joinIssues(validateSchema(wrong, schema))
		if first != second || !strings.HasPrefix(first, "Invalid input: expected "+zodType(types[0])+", received ") {
			t.Fatalf("schema %s ← %s: %q then %q", encode(schema), encode(wrong), first, second)
		}
	}
}

// Invariant (EXHAUSTIVE over the listed cases; the expected strings are
// zod 4.6.7's own output for the zod schema each JSON Schema is listed
// from): issues come in zod's order (shape order, depth first, then the
// container's own checks) and each carries its own path.
func TestInvariant_IssueOrderAndPaths(t *testing.T) {
	const nested = `{"type":"object","properties":{"user":{"type":"object","properties":{"name":{"type":"string","minLength":2},` +
		`"tags":{"maxItems":2,"type":"array","items":{"type":"string","enum":["x","y"]}}},"required":["name","tags"],"additionalProperties":false},` +
		`"n":{"type":"integer","minimum":1,"maximum":5},"opt":{"type":["string","null"]}},"required":["user","n"],"additionalProperties":false}`
	cases := []struct{ schema, value, want string }{
		{nested, `{"user":{"name":"a","tags":["x","q"]},"n":9.5,"opt":7,"zz":1}`,
			`user.name: Too small: expected string to have >=2 characters, user.tags.1: Invalid option: expected one of "x"|"y", n: Invalid input: expected int, received number, opt: Invalid input: expected string, received number, Unrecognized key: "zz"`},
		{nested, `{"user":{"name":"ab","tags":["x"]},"n":0}`, `n: Too small: expected number to be >=1`},
		{`{"type":"string","minLength":3,"maxLength":1,"pattern":"^a$"}`, `"bb"`,
			`Too small: expected string to have >=3 characters, Too big: expected string to have <=1 characters, Invalid string: must match pattern /^a$/`},
		{`{"type":"number","minimum":5,"maximum":1,"multipleOf":2}`, `3`,
			`Too small: expected number to be >=5, Too big: expected number to be <=1, Invalid number: must be a multiple of 2`},
		{`{"type":"integer","maximum":5}`, `9007199254740992`, `Too big: expected int to be <=9007199254740991, Too big: expected number to be <=5`},
		{`{"type":"integer"}`, `1e300`, `Too big: expected int to be <=9007199254740991`},
		{`{"type":"string","minLength":2}`, `"😀"`, ``},
		{`{"type":"number","minimum":1e21}`, `0`, `Too small: expected number to be >=1e+21`},
	}
	for _, c := range cases {
		if got := joinIssues(validateSchema(mustDecode(t, c.value), mustDecode(t, c.schema).(obj))); got != c.want {
			t.Errorf("%s ← %s =\n%q, want\n%q", c.schema, c.value, got, c.want)
		}
	}
}

// Invariant (PROPERTY, fuzz): the validator never panics on any schema
// and value, is deterministic, and its paths hold only keys and indexes.
func FuzzValidateSchema(f *testing.F) {
	for _, s := range [][2]string{
		{`{"type":"object","properties":{"a":{"type":"integer"}},"required":["a","b"],"additionalProperties":{"type":"string"}}`, `{"a":1.5,"c":2}`},
		{`{"type":["string","number","null"],"minLength":"x","pattern":"("}`, `"a"`},
		{`{"anyOf":[{"type":"string"},5],"oneOf":[{},{}]}`, `1`},
		{`{"enum":[1,"1",{"a":1}],"const":null}`, `{"a":1}`},
		{`{"type":"array","items":{"type":"array","items":{"type":"null"}},"minItems":1e999}`, `[[null,1]]`},
		{`{"properties":5,"required":5,"items":5,"type":5}`, `{}`},
		{`{"type":"number","multipleOf":0,"minimum":-0}`, `1e999`},
	} {
		f.Add([]byte(s[0]), []byte(s[1]))
	}
	f.Fuzz(func(t *testing.T, rawSchema, rawValue []byte) {
		s, err := decodeJSON(rawSchema)
		schema, ok := s.(obj)
		if err != nil || !ok {
			return
		}
		v, err := decodeJSON(rawValue)
		if err != nil {
			return
		}
		issues := validateSchema(v, schema)
		if first, second := joinIssues(issues), joinIssues(validateSchema(v, schema)); first != second {
			t.Fatalf("not deterministic: %q then %q", first, second)
		}
		for _, is := range issues {
			if is.message == "" {
				t.Fatalf("an issue without a message at %v", is.path)
			}
			for _, p := range is.path {
				switch p.(type) {
				case string, int:
				default:
					t.Fatalf("path segment %T", p)
				}
			}
		}
	})
}

// ── OAuth state machine ──────────────────────────────────────────────

type oauthFlow struct {
	e        *env
	clientID string
	redirect string
}

func newFlow(t *testing.T) *oauthFlow {
	e := newEnv(t, setup{})
	reg := e.register(`{"client_name":"A","redirect_uris":["http://127.0.0.1:3000/cb"],"token_endpoint_auth_method":"none"}`)
	return &oauthFlow{e: e, clientID: reg["client_id"].(string), redirect: "http://127.0.0.1:3000/cb"}
}

func (f *oauthFlow) exchange(code string, override url.Values) response {
	v := url.Values{"grant_type": {"authorization_code"}, "client_id": {f.clientID}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {f.redirect}}
	for k, vals := range override {
		v[k] = vals
	}
	return f.e.form("/oauth/token", v, nil)
}

func (f *oauthFlow) refresh(token string) response {
	return f.e.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {f.clientID}, "refresh_token": {token}}, nil)
}

// tokens runs the whole flow.
func (f *oauthFlow) tokens(t *testing.T) (access, refresh string) {
	t.Helper()
	r := f.exchange(f.e.approve(f.clientID, f.redirect), nil)
	if r.status != 200 {
		t.Fatalf("exchange = %d %s", r.status, r.body)
	}
	m := r.json(t)
	return m["access_token"].(string), m["refresh_token"].(string)
}

// works reports whether a bearer credential is let into /mcp.
func (f *oauthFlow) works(credential string) int {
	return f.e.rpc(credential, `{"jsonrpc":"2.0","id":1,"method":"ping"}`).status
}

func (f *oauthFlow) connections(t *testing.T) int {
	t.Helper()
	data, _, _, _ := f.e.account("GET", "/connections", "").envelope(t)
	var list []json.RawMessage
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("connections = %s", data)
	}
	return len(list)
}

func oauthError(t *testing.T, r response) string {
	t.Helper()
	return fmt.Sprintf("%d %v", r.status, r.json(t)["error"])
}

// Invariant (EXHAUSTIVE over the 4 pairs of answers): a pending
// authorization request is answered at most once, whichever way.
func TestInvariant_AuthorizationRequestSingleUse(t *testing.T) {
	f := newFlow(t)
	for _, first := range []bool{true, false} {
		for _, second := range []bool{true, false} {
			loc := f.e.authorize(url.Values{"client_id": {f.clientID}, "redirect_uri": {f.redirect}, "response_type": {"code"},
				"code_challenge": {challenge}, "code_challenge_method": {"S256"}})
			path := "/authorizations/" + loc.Query().Get("request")
			if r := f.e.account("POST", path, fmt.Sprintf(`{"approve":%v}`, first)); r.status != 200 {
				t.Fatalf("first answer (%v) = %d %s", first, r.status, r.body)
			}
			r := f.e.account("POST", path, fmt.Sprintf(`{"approve":%v}`, second))
			if _, code, _, _ := r.envelope(t); r.status != 404 || code != "AUTHORIZATION_REQUEST_NOT_FOUND" {
				t.Errorf("%v then %v: second answer = %d %s", first, second, r.status, r.body)
			}
		}
	}
}

// Invariant (EXHAUSTIVE over the 6 first attempts): an authorization code
// yields at most one grant: any first presentation, good or bad, spends
// it, and only a good first presentation makes a grant.
func TestInvariant_CodeYieldsAtMostOneGrant(t *testing.T) {
	f := newFlow(t)
	other := f.e.register(`{"redirect_uris":["http://127.0.0.1:3000/cb"],"token_endpoint_auth_method":"none"}`)["client_id"].(string)
	cases := []struct {
		name     string
		override url.Values
		first    string
		grants   int
	}{
		{"good", nil, "200 <nil>", 1},
		{"wrong verifier", url.Values{"code_verifier": {verifier + "x"}}, "400 invalid_grant", 0},
		{"wrong redirect_uri", url.Values{"redirect_uri": {"http://127.0.0.1:3000/other"}}, "400 invalid_grant", 0},
		{"wrong client", url.Values{"client_id": {other}}, "400 invalid_grant", 0},
		{"wrong resource", url.Values{"resource": {"https://elsewhere.example.com/mcp"}}, "400 invalid_target", 0},
		{"challenge as verifier", url.Values{"code_verifier": {challenge}}, "400 invalid_grant", 0},
	}
	total := 0
	for _, c := range cases {
		code := f.e.approve(f.clientID, f.redirect)
		if got := oauthError(t, f.exchange(code, c.override)); got != c.first {
			t.Errorf("%s: first presentation = %s, want %s", c.name, got, c.first)
		}
		if got := oauthError(t, f.exchange(code, nil)); got != "400 invalid_grant" {
			t.Errorf("%s: second presentation = %s, want 400 invalid_grant", c.name, got)
		}
		total += c.grants
		if got := f.connections(t); got != total {
			t.Errorf("%s: %d grants, want %d", c.name, got, total)
		}
	}
}

// Invariant (EXHAUSTIVE over a 6-step chain): refresh rotation keeps one
// live pair per grant: after each refresh the previous access and refresh
// tokens are dead, the new ones work, and there is still one connection.
func TestInvariant_RefreshRotationKeepsOneLivePair(t *testing.T) {
	f := newFlow(t)
	access, refresh := f.tokens(t)
	for step := 1; step <= 6; step++ {
		f.e.now = f.e.now.Add(time.Minute)
		r := f.refresh(refresh)
		if r.status != 200 {
			t.Fatalf("step %d: refresh = %d %s", step, r.status, r.body)
		}
		m := r.json(t)
		newAccess, newRefresh := m["access_token"].(string), m["refresh_token"].(string)
		if m["expires_in"] != float64(3600) || m["token_type"] != "Bearer" || m["scope"] != "mcp" {
			t.Fatalf("step %d: token response = %s", step, r.body)
		}
		if got := oauthError(t, f.refresh(refresh)); got != "400 invalid_grant" {
			t.Errorf("step %d: the spent refresh token = %s", step, got)
		}
		if a, b, n := f.works(access), f.works(newAccess), f.connections(t); a != 401 || b != 200 || n != 1 {
			t.Errorf("step %d: old access = %d, new access = %d, connections = %d; want 401, 200, 1", step, a, b, n)
		}
		access, refresh = newAccess, newRefresh
	}
}

// Invariant (EXHAUSTIVE at each boundary, clock mocked): a credential is
// good strictly before its expiry and dead from that millisecond on:
// access tokens after 1 h, refresh tokens after 30 d, codes after 5 min.
func TestInvariant_ExpiryBoundaries(t *testing.T) {
	f := newFlow(t)
	start := f.e.now
	access, refresh := f.tokens(t)
	f.e.now = start.Add(time.Hour - time.Millisecond)
	if got := f.works(access); got != 200 {
		t.Errorf("access token 1 ms before expiry = %d", got)
	}
	f.e.now = start.Add(time.Hour)
	if got := f.works(access); got != 401 {
		t.Errorf("access token at expiry = %d", got)
	}
	f.e.now = start.Add(30 * 24 * time.Hour)
	if got := oauthError(t, f.refresh(refresh)); got != "400 invalid_grant" {
		t.Errorf("refresh token at expiry = %s", got)
	}
	f.e.now = start.Add(30*24*time.Hour - time.Millisecond)
	if r := f.refresh(refresh); r.status != 200 {
		t.Errorf("refresh token 1 ms before expiry = %d %s", r.status, r.body)
	}

	f.e.now = start
	code := f.e.approve(f.clientID, f.redirect)
	f.e.now = start.Add(5*time.Minute + time.Millisecond)
	if got := oauthError(t, f.exchange(code, nil)); got != "400 invalid_grant" {
		t.Errorf("code after its TTL = %s", got)
	}
	f.e.now = start
	code = f.e.approve(f.clientID, f.redirect)
	f.e.now = start.Add(5*time.Minute - time.Millisecond)
	if r := f.exchange(code, nil); r.status != 200 {
		t.Errorf("code 1 ms before its TTL = %d %s", r.status, r.body)
	}
}

// Invariant (PROPERTY, 8 racing requests, run under -race): of
// concurrent presentations of one code, and of one refresh token, exactly
// one wins and the rest are refused as invalid_grant, none with a 5xx.
func TestInvariant_ConcurrentUseHasOneWinner(t *testing.T) {
	f := newFlow(t)
	race := func(name string, do func() response) {
		var wg sync.WaitGroup
		results := make([]response, 8)
		for i := range results {
			wg.Add(1)
			go func() { defer wg.Done(); results[i] = do() }()
		}
		wg.Wait()
		won, refused := 0, 0
		for _, r := range results {
			switch {
			case r.status == 200:
				won++
			case r.status == 400 && strings.Contains(string(r.body), `"invalid_grant"`):
				refused++
			default:
				t.Errorf("%s: %d %s", name, r.status, r.body)
			}
		}
		if won != 1 || refused != 7 {
			t.Errorf("%s: %d won, %d refused; want 1 and 7", name, won, refused)
		}
	}
	code := f.e.approve(f.clientID, f.redirect)
	race("code", func() response { return f.exchange(code, nil) })
	_, refresh := f.tokens(t)
	race("refresh", func() response { return f.refresh(refresh) })
	if got := f.connections(t); got != 2 {
		t.Errorf("connections = %d, want 2", got)
	}
}

// Invariant (EXHAUSTIVE over both token kinds × own/other client):
// revocation ends the whole grant, and only for the client it belongs to.
func TestInvariant_RevocationIsScopedToTheClient(t *testing.T) {
	f := newFlow(t)
	other := f.e.register(`{"redirect_uris":["http://127.0.0.1:3000/cb"],"token_endpoint_auth_method":"none"}`)["client_id"].(string)
	for _, kind := range []string{"access", "refresh"} {
		access, refresh := f.tokens(t)
		token := map[string]string{"access": access, "refresh": refresh}[kind]
		if r := f.e.form("/oauth/revoke", url.Values{"client_id": {other}, "token": {token}}, nil); r.status != 200 {
			t.Fatalf("%s: revoke by another client = %d %s", kind, r.status, r.body)
		}
		if got := f.works(access); got != 200 {
			t.Errorf("%s: another client's revoke ended the grant (%d)", kind, got)
		}
		if r := f.e.form("/oauth/revoke", url.Values{"client_id": {f.clientID}, "token": {token}}, nil); r.status != 200 {
			t.Fatalf("%s: revoke = %d %s", kind, r.status, r.body)
		}
		if a, b := f.works(access), oauthError(t, f.refresh(refresh)); a != 401 || b != "400 invalid_grant" {
			t.Errorf("%s: after revoke, access = %d, refresh = %s", kind, a, b)
		}
	}
}

// Invariant (EXHAUSTIVE over the listed headers): a malformed or wrong
// client authentication is a 401 invalid_client, never a 5xx.
func TestInvariant_ClientAuthenticationNeverFails5xx(t *testing.T) {
	f := newFlow(t)
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, h := range []string{"Basic", "Basic ", "basic !!!", "Basic " + b64("nocolon"), "Basic " + b64("%zz:x"), "Basic " + b64("a:%zz"),
		"Basic " + b64(":"), "Basic " + b64("unknown:secret"), "BASIC " + b64(f.clientID+"x:"), "Basic " + b64("\xff:\xff")} {
		r := f.e.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"}}, map[string]string{"Authorization": h})
		if got := oauthError(t, r); got != "401 invalid_client" {
			t.Errorf("Authorization %q = %s, want 401 invalid_client", h, got)
		}
	}
}

// Invariant (RFC 7636 appendix B's worked example): the PKCE relation is
// challenge = BASE64URL(SHA256(verifier)), unpadded.
func TestInvariant_PKCERelation(t *testing.T) {
	if got := S256Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("S256Challenge = %s", got)
	}
}

// Invariant (EXHAUSTIVE over 2 registrations × 1620 requested URIs): a
// redirect is accepted only when it is registered as written, or differs
// from a registered http loopback URI in its port alone; never to a host,
// path or query that is not registered, and never for https.
func TestInvariant_RedirectMatching(t *testing.T) {
	registered := []string{"http://127.0.0.1/cb", "https://app.example.org/cb?x=1"}
	accepted := 0
	for _, scheme := range []string{"http", "https", "HTTP"} {
		for _, host := range []string{"127.0.0.1", "localhost", "app.example.org", "evil.example", "127.0.0.1.evil.example", "[::1]"} {
			for _, port := range []string{"", ":1", ":65535"} {
				for _, path := range []string{"", "/", "/cb", "/cb/", "/cb/../x", "/CB"} {
					for _, query := range []string{"", "?x=1", "?x=2", "?x=1&y=2", "?"} {
						requested := scheme + "://" + host + port + path + query
						exact := requested == registered[0] || requested == registered[1]
						// "?" is the empty query: the same URI.
						loopback := strings.EqualFold(scheme, "http") && host == "127.0.0.1" && path == "/cb" && (query == "" || query == "?")
						got := redirectURIMatches(registered, requested)
						if got != (exact || loopback) {
							t.Errorf("redirectURIMatches(%s) = %v", requested, got)
						}
						if got {
							accepted++
						}
					}
				}
			}
		}
	}
	if accepted != 13 { // http and HTTP × three ports × ("" and "?") on 127.0.0.1/cb, and the https URI as written
		t.Errorf("accepted %d redirects, want 13", accepted)
	}
}

// Invariant (EXHAUSTIVE over the listed spellings): the audience check
// ignores a fragment, one trailing slash and the host's case, and nothing
// else: another path, host, scheme, port or query is another resource.
func TestInvariant_ResourceComparison(t *testing.T) {
	const resource = "https://app.example.com/mcp"
	same := []string{"https://app.example.com/mcp", "https://app.example.com/mcp/", "https://app.example.com/mcp#x", "https://APP.example.COM/mcp"}
	different := []string{"https://app.example.com/mcp2", "https://app.example.com/", "https://app.example.com", "http://app.example.com/mcp",
		"https://app.example.com:8443/mcp", "https://app.example.com/mcp?x=1", "https://evil.example/mcp", "https://app.example.com/MCP",
		"https://app.example.com/mcp//", "https://app.example.com.evil.example/mcp", "", "mcp"}
	for _, v := range same {
		if !sameResource(v, resource) || !sameResource(resource, v) {
			t.Errorf("%q is not the resource", v)
		}
	}
	for _, v := range different {
		if sameResource(v, resource) || sameResource(resource, v) {
			t.Errorf("%q is taken for the resource", v)
		}
	}
}

// Invariant (PROPERTY): whatever the client's state is, the authorization
// response returns it unchanged, with iss, beside the redirect's own query.
func TestInvariant_ClientRedirectCarriesState(t *testing.T) {
	e := newEnv(t, setup{})
	prop := func(state string) bool {
		state = strings.ToValidUTF8(state, "?")
		code := "c"
		to := e.svc.clientRedirect("http://127.0.0.1:9/cb?keep=1&iss=spoofed", [][2]*string{kvp("code", &code), kvp("state", &state), kvp("absent", nil)})
		u, err := url.Parse(to)
		if err != nil {
			return false
		}
		q := u.Query()
		return u.Host == "127.0.0.1:9" && u.Path == "/cb" && len(q) == 4 && q.Get("state") == state && q.Get("code") == "c" &&
			q.Get("keep") == "1" && len(q["iss"]) == 1 && q.Get("iss") == "https://app.example.com"
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}

// Invariant (PROPERTY): a scope string parses to its distinct names in
// first-seen order, never empty, and parsing is idempotent.
func TestInvariant_ParseScope(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	names := []string{"mcp", "a", "b", "", "mcp", " "}
	for i := 0; i < 5000; i++ {
		var parts []string
		for j, n := 0, r.IntN(6); j < n; j++ {
			parts = append(parts, names[r.IntN(len(names))])
		}
		got := parseScope(strings.Join(parts, " "))
		seen := map[string]bool{}
		for _, s := range got {
			if s == "" || strings.Contains(s, " ") || seen[s] {
				t.Fatalf("parseScope(%q) = %q", parts, got)
			}
			seen[s] = true
		}
		if again := parseScope(strings.Join(got, " ")); len(got) == 0 || fmt.Sprint(again) != fmt.Sprint(got) {
			t.Fatalf("parseScope(%q) = %q, then %q", parts, got, again)
		}
	}
	if got := fmt.Sprint(parseScope(" b  a b mcp a ")); got != "[b a mcp]" {
		t.Fatalf("parseScope = %s", got)
	}
}

// Invariant (EXHAUSTIVE at each range's edges): the private, loopback,
// link-local and CGNAT ranges are internal up to their last address and
// not one past it.
func TestInvariant_InternalHostRanges(t *testing.T) {
	internal := []string{"0.0.0.0", "10.0.0.0", "10.255.255.255", "127.0.0.1", "127.255.255.255", "100.64.0.0", "100.127.255.255",
		"169.254.0.0", "169.254.255.255", "172.16.0.0", "172.31.255.255", "192.168.0.0", "192.168.255.255",
		"localhost", "LOCALHOST", "a.localhost", "printer.local", "[::1]", "::1", "fe80::1"}
	public := []string{"1.0.0.0", "9.255.255.255", "11.0.0.0", "126.255.255.255", "128.0.0.0", "100.63.255.255", "100.128.0.0",
		"169.253.255.255", "169.255.0.0", "172.15.255.255", "172.32.0.0", "192.167.255.255", "192.169.0.0", "example.com", "localhost.example.com"}
	for _, h := range internal {
		if !isInternalHost(h) {
			t.Errorf("%s is not taken for internal", h)
		}
	}
	for _, h := range public {
		if isInternalHost(h) {
			t.Errorf("%s is taken for internal", h)
		}
	}
}

// Invariant (PROPERTY + literals): timestamps print as JavaScript's
// Date#toISOString and read back to the same millisecond.
func TestInvariant_ISOTime(t *testing.T) {
	if a, b := isoTime(0), isoTime(1_700_000_000_123); a != "1970-01-01T00:00:00.000Z" || b != "2023-11-14T22:13:20.123Z" {
		t.Fatalf("isoTime = %s, %s", a, b)
	}
	r := rand.New(rand.NewPCG(5, 6))
	for i := 0; i < 5000; i++ {
		ms := r.Int64N(253402300800000) // through year 9999
		s := isoTime(ms)
		back, err := time.Parse("2006-01-02T15:04:05.000Z", s)
		if err != nil || back.UnixMilli() != ms || len(s) != 24 {
			t.Fatalf("isoTime(%d) = %s (%v)", ms, s, err)
		}
	}
}

// ── Concurrency ──────────────────────────────────────────────────────

// Invariant (PROPERTY, run under -race): notifications sent from several
// goroutines of one tool each arrive whole, before the result, and a
// Notify after the answer is an error, not a write to a finished response.
func TestInvariant_NotifyIsSerializedAndEndsWithTheAnswer(t *testing.T) {
	e := newEnv(t, setup{})
	release, late := make(chan struct{}), make(chan error, 1)
	e.svc.AddTool(Tool{Name: "fanout", Handler: func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = Notify(ctx, "notifications/progress", obj{{"progress", 1}})
			}()
		}
		wg.Wait()
		go func() { <-release; late <- Notify(ctx, "notifications/progress", nil) }()
		return "done", nil
	}})
	key := e.svc.mustKey(t, e.adaID)
	for _, c := range []struct {
		name, body, last string
		hdr              map[string]string
	}{
		{"modern", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{` + envelope + `,"name":"fanout"}}`,
			`{"result":{"content":[{"type":"text","text":"done"}],"resultType":"complete",` + stampedMeta + `},"jsonrpc":"2.0","id":1}`, modern("tools/call", "fanout")},
		{"legacy", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fanout"}}`,
			`{"result":{"content":[{"type":"text","text":"done"}]},"jsonrpc":"2.0","id":1}`, legacy()},
	} {
		r := e.post(key, c.hdr, c.body)
		note := `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`
		expect(t, c.name, r, 200, sseHeaders, sse(note, note, note, note, note, note, note, note, c.last))
		release <- struct{}{}
		if err := <-late; err == nil || err.Error() != "mcp: the request has been answered" {
			t.Errorf("%s: Notify after the answer = %v", c.name, err)
		}
	}
}

// Invariant (EXHAUSTIVE at the limit): the listen bus holds at most
// maxSubscriptions streams, and a removed one frees its place.
func TestInvariant_SubscriptionLimit(t *testing.T) {
	var b listenBus
	var subs []*subscription
	for i := 0; i < 1024; i++ {
		sub, ok := b.add()
		if !ok || b.full() != (i == 1023) {
			t.Fatalf("subscription %d: ok=%v full=%v", i+1, ok, b.full())
		}
		subs = append(subs, sub)
	}
	if _, ok := b.add(); ok {
		t.Fatal("subscription 1025 was taken")
	}
	b.remove(subs[0])
	b.remove(subs[0])
	if _, ok := b.add(); !ok || !b.full() {
		t.Fatal("a removed subscription did not free one place")
	}
}

// ── Fixed: invariants that did not hold ─────────────────────

// Fixed; this did not hold: "numbers print the way JavaScript prints them".
// JavaScript switches to exponent form below 1e-6; jsNumber switches
// below 1e-7, so [1e-7, 1e-6) prints in the wrong form (in an echoed
// value, and in a "Too small: expected number to be >…" message).
func TestFixed_SmallNumbersPrintUnlikeJavaScript(t *testing.T) {
	for _, c := range [][2]string{{`1e-7`, `1e-7`}, {`1.5e-7`, `1.5e-7`}, {`0.000000999`, `9.99e-7`}} {
		if got := string(encode(mustDecode(t, c[0]))); got != c[1] {
			t.Errorf("encode(%s) = %s, want %s (JSON.stringify)", c[0], got, c[1])
		}
	}
	schema := mustDecode(t, `{"type":"number","exclusiveMinimum":1e-7}`).(obj)
	const want = `Too small: expected number to be >1e-7` // zod 4.6.7: z.number().gt(1e-7) ← 0
	if got := joinIssues(validateSchema(mustDecode(t, `0`), schema)); got != want {
		t.Errorf("issues = %q, want %q", got, want)
	}
}

// Fixed; this did not hold: "a tool runs only with arguments its schema accepts"
// (ToolHandler's doc). A number too big for a float64 passes
// {"type":"number"} and reaches the handler as null. zod refuses it
// ("expected number, received Infinity"), so groot never runs the tool.
func TestFixed_OverflowingNumberReachesHandlerAsNull(t *testing.T) {
	s := &Service{opt: Options{ServerName: "groot", ServerVersion: "1.0.0"}}
	var got []string
	s.AddTool(Tool{Name: "scale", InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"number"}},"required":["x"]}`),
		Handler: func(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
			got = append(got, string(args))
			return "ran", nil
		}})
	rec := serve(s, "POST", http.Header{"Content-Type": {"application/json"}, "Accept": {accept}},
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"scale","arguments":{"x":1e999}}}`))
	want := sse(`{"result":{"content":[{"type":"text","text":"Input validation error: Invalid arguments for tool scale: x: Invalid input: expected number, received Infinity"}],"isError":true},"jsonrpc":"2.0","id":1}`)
	if len(got) != 0 || rec.Body.String() != want {
		t.Fatalf("the handler ran with %q; answer =\n%s\nwant\n%s", got, rec.Body, want)
	}
}

// multipleOf is zod's: the quotient within a few rounding errors of a
// whole number. math.Mod(0.3, 0.1) is 0.09999999999999998, which refused
// 0.3. The verdicts are zod 4.6.7's own.
func TestFixed_MultipleOfDecimal(t *testing.T) {
	for _, c := range []struct {
		v, step string
		ok      bool
	}{
		{"0.3", "0.1", true}, {"0.7", "0.1", true}, {"1.1", "0.1", true}, {"4.35", "0.01", true},
		{"0.35", "0.1", false}, {"3e-7", "1e-7", true}, {"2.5e-7", "1e-7", false}, {"1e21", "3", true},
		{"-1.5", "0.5", true}, {"0", "7", true}, {"5", "2", false}, {"7", "7", true},
		{"123456789.123", "0.01", false}, {"33.33", "0.01", true}, {"0.30000000000000004", "0.1", true},
		{"1e-7", "0.1", false}, {"0.3", "1.5e-7", true}, {"5", "0.25", true}, {"7", "0.3", false},
	} {
		schema := mustDecode(t, `{"type":"number","multipleOf":`+c.step+`}`).(obj)
		want := ""
		if !c.ok {
			want = "Invalid number: must be a multiple of " + jsNumber(mustFloat(t, c.step))
		}
		if got := joinIssues(validateSchema(mustDecode(t, c.v), schema)); got != want {
			t.Errorf("%s multipleOf %s = %q, want %q", c.v, c.step, got, want)
		}
	}
}

func mustFloat(t *testing.T, s string) float64 {
	t.Helper()
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Fixed; this did not hold: "in zod v4's order and words". zod checks an array's
// maximum length first and stops there; the item issues are not reported.
func TestFixed_MaxItemsHidesItemIssues(t *testing.T) {
	schema := mustDecode(t, `{"type":"array","items":{"type":"string"},"maxItems":1}`).(obj)
	const want = `Too big: expected array to have <=1 items` // zod 4.6.7: z.array(z.string()).max(1) ← [1,2]
	if got := joinIssues(validateSchema(mustDecode(t, `[1,2]`), schema)); got != want {
		t.Fatalf("[1,2] = %q, want %q", got, want)
	}
}

// Fixed; this did not hold: "objects keep their key order (JavaScript insertion
// order)". JavaScript lists integer-like keys first, ascending, so
// JSON.parse('{"b":1,"2":2}') is {"2":2,"b":1}, and zod names the
// unrecognized keys in that order.
func TestFixed_IntegerKeysComeFirstInJavaScript(t *testing.T) {
	if got := string(encode(mustDecode(t, `{"2":1,"b":2,"1":3}`))); got != `{"1":3,"2":1,"b":2}` {
		t.Errorf("echo = %s, want %s (JSON.stringify(JSON.parse(…)))", got, `{"1":3,"2":1,"b":2}`)
	}
	schema := mustDecode(t, `{"type":"object","properties":{},"additionalProperties":false}`).(obj)
	const want = `Unrecognized keys: "2", "b"` // zod 4.6.7: z.strictObject({}) ← {"b":1,"2":2}
	if got := joinIssues(validateSchema(mustDecode(t, `{"b":1,"2":2}`), schema)); got != want {
		t.Errorf("issues = %q, want %q", got, want)
	}
}

// A known difference from the SDK, kept: a lone surrogate escape in a
// request ("\ud800", which is not a character) is kept by JSON.parse and
// written back as \ud800 by JSON.stringify. Go's decoder reads it as
// U+FFFD, so that is what echoes here. Keeping it would take a JSON string
// reader of our own; no client sends one.
func TestKnownDifference_LoneSurrogateEchoesAsReplacementCharacter(t *testing.T) {
	rec := serve(bareService(false), "POST", http.Header{"Content-Type": {"application/json"}, "Accept": {accept}},
		[]byte(`{"jsonrpc":"2.0","id":"\ud800","method":"ping"}`))
	if want := sse(`{"result":{},"jsonrpc":"2.0","id":"�"}`); rec.Body.String() != want {
		t.Fatalf("answer = %q, want %q", rec.Body, want)
	}
}

// Fixed; this did not hold: "a loopback redirect may use any port" is the only
// licence redirectURIMatches claims, and registration refuses a fragment
// (redirectURIProblem). Yet a loopback redirect is also accepted with a
// fragment or with userinfo that was never registered.
func TestFixed_LoopbackRedirectAcceptsMoreThanAPort(t *testing.T) {
	registered := []string{"http://127.0.0.1/cb"}
	for _, requested := range []string{"http://127.0.0.1:9/cb#fragment", "http://user:pw@127.0.0.1:9/cb"} {
		if redirectURIMatches(registered, requested) {
			t.Errorf("%s is accepted for %s (redirectURIProblem: %q)", requested, registered[0], redirectURIProblem(requested))
		}
	}
}

// Fixed; this did not hold: "a tool's return value is a *ToolResult, a string, or
// any other value" is total. A handler returning a nil *ToolResult (a
// typed nil, as `var r *ToolResult; return r, nil` gives) panics the
// request instead of being answered.
func TestFixed_NilToolResultPanics(t *testing.T) {
	s := &Service{opt: Options{ServerName: "groot", ServerVersion: "1.0.0"}}
	s.AddTool(Tool{Name: "nothing", Handler: func(context.Context, Caller, json.RawMessage) (any, error) {
		var r *ToolResult
		return r, nil
	}})
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("tools/call panicked: %v", p)
		}
	}()
	rep := s.answer(context.Background(), Caller{}, message{id: json.Number("1"), method: "tools/call", params: obj{{"name", "nothing"}}}, false)
	if rep.err != nil || rep.result == nil {
		t.Fatalf("reply = %+v", rep)
	}
}

// Fixed; this did not hold: "reading a body costs time in proportion to its size".
// obj.set scanned every earlier key for each new one, so an object of n
// distinct keys cost n²: 160,000 keys held a core for 34 s. Linear, the
// 200,000 here take a fraction of a second; the limit is far from both.
func TestFixed_ObjectDecodingIsQuadratic(t *testing.T) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i := 0; i < 200000; i++ {
		fmt.Fprintf(&b, `"k%d":1,`, i)
	}
	b.WriteString(`"z":1}`)
	start := time.Now()
	if _, err := decodeJSON(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("200,000 keys took %v", took)
	}
}

// As zod 4.6.7 answers: a schema that names no type takes Infinity, one
// that says number does not.
func TestInfinityUnderAnUntypedSchema(t *testing.T) {
	v := mustDecode(t, `{"a":1e999}`)
	if issues := validateSchema(v, mustDecode(t, `{"type":"object","properties":{"a":{}}}`).(obj)); len(issues) != 0 {
		t.Errorf("no type: %s", joinIssues(issues))
	}
	issues := validateSchema(v, mustDecode(t, `{"type":"object","properties":{"a":{"type":"number"}}}`).(obj))
	if got := joinIssues(issues); got != "a: Invalid input: expected number, received Infinity" {
		t.Errorf("number: %q", got)
	}
}

// A redirect URI is registered without a fragment, and a bare "#" is one.
func TestRedirectURIWithABareHashIsRefused(t *testing.T) {
	for uri, want := range map[string]string{
		"http://127.0.0.1:9/cb#":  "http://127.0.0.1:9/cb# has a fragment",
		"https://app.example/cb#": "https://app.example/cb# has a fragment",
		"https://app.example/cb":  "",
	} {
		if got := redirectURIProblem(uri); got != want {
			t.Errorf("%s: %q, want %q", uri, got, want)
		}
	}
}
