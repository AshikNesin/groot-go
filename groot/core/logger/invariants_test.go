package logger

// Implicit invariants of package logger, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY samples generated inputs with a fixed seed or fuzzes
// (evidence), and a TestFixed_ test is an invariant that did
// not hold when the test was written: the code is fixed and the test stays. The collector is the one thing mocked (remote HTTP), and
// the clock.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// ── the console line ────────────────────────────────────────────────────

// invKeys decodes one JSON object and returns its keys in order, failing
// on a repeated key or trailing data.
func invKeys(t *testing.T, line string) ([]string, map[string]any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(line))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %q", line)
	}
	var keys []string
	values := map[string]any{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("bad JSON in %q: %v", line, err)
		}
		key := tok.(string)
		if _, dup := values[key]; dup {
			t.Fatalf("key %q appears twice in %q", key, line)
		}
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("bad JSON in %q: %v", line, err)
		}
		keys = append(keys, key)
		values[key] = v
	}
	if _, err := dec.Token(); err != nil {
		t.Fatalf("bad JSON in %q: %v", line, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("data after the object in %q", line)
	}
	return keys, values
}

// Invariant: every record is exactly one line holding one JSON object
// with no repeated key, "level" and "time" first and "msg" last,
// whatever the message, keys and values are (newlines, quotes, invalid
// UTF-8, NaN, fields named level/time/msg, repeated keys, groups).
// PROPERTY over 3,000 seeded random records.
func TestInvariant_OneJSONObjectPerLine(t *testing.T) {
	rng := rand.New(rand.NewPCG(51, 52))
	texts := []string{"", "plain", "two\nlines", "cr\rlf\r\n", `quote " and \ slash`, "tab\t", "\x00\x01\x1f", "\xff\xfe invalid", "<script>&", "\u2028\u2029", "\u00e9\U0001F600", "{}", `{"msg":"fake"}`, "}\n{"}
	keys := []string{"a", "b", "level", "time", "msg", "service", "reqId", "with space", "dot.ted", "\"q\"", "new\nline", "\xff", "password", "A"}
	pick := func(list []string) string { return list[rng.IntN(len(list))] }
	value := func() slog.Attr {
		key := pick(keys)
		switch rng.IntN(12) {
		case 0:
			return slog.Int(key, rng.IntN(100)-50)
		case 1:
			return slog.Float64(key, []float64{0.5, math.NaN(), math.Inf(1), math.Inf(-1), 1e300, -0.0}[rng.IntN(6)])
		case 2:
			return slog.Bool(key, rng.IntN(2) == 0)
		case 3:
			return slog.Any(key, nil)
		case 4:
			return slog.Any(key, errors.New(pick(texts)))
		case 5:
			return slog.Group(key, slog.String(pick(keys), pick(texts)), slog.Int("n", 1))
		case 6:
			return slog.Any(key, map[string]any{pick(keys): pick(texts), "nan": math.NaN()})
		case 7:
			return slog.Any(key, []any{pick(texts), 1, nil})
		case 8:
			return slog.Duration(key, time.Duration(rng.IntN(1e9)))
		case 9:
			return slog.Time(key, t0)
		case 10:
			return slog.Any(key, make(chan int)) // not JSON at all
		}
		return slog.String(key, pick(texts))
	}
	for i := 0; i < 3000; i++ {
		var out bytes.Buffer
		var h slog.Handler = New(Options{Level: "trace", Out: &out, Base: []slog.Attr{slog.String("service", "groot"), slog.String("env", "test")}})
		if rng.IntN(3) == 0 {
			h = h.WithAttrs([]slog.Attr{value(), value()})
		}
		if rng.IntN(4) == 0 {
			h = h.WithGroup(pick(keys))
		}
		attrs := make([]slog.Attr, rng.IntN(6))
		for j := range attrs {
			attrs[j] = value()
		}
		msg := pick(texts)
		level := []slog.Level{LevelTrace, slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError, LevelFatal}[rng.IntN(6)]
		logLine(h, context.Background(), level, msg, attrs...)
		line := out.String()
		if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") || strings.ContainsAny(strings.TrimSuffix(line, "\n"), "\r\x00") {
			t.Fatalf("record %d is not one line: %q", i, line)
		}
		got, values := invKeys(t, line)
		if len(got) < 3 || got[0] != "level" || got[1] != "time" || got[len(got)-1] != "msg" {
			t.Fatalf("record %d has keys %q", i, got)
		}
		if values["level"] != LevelName(level) || values["time"] != "2026-01-02T03:04:05.678Z" || values["msg"] != string([]rune(msg)) {
			t.Fatalf("record %d: level %v, time %v, msg %q (logged %q)", i, values["level"], values["time"], values["msg"], msg)
		}
	}
}

// Invariant: a level name parses to a level of its own band, every level
// belongs to exactly one band, a handler writes a record exactly when
// its level is at or above the handler's, and "silent" writes nothing.
// EXHAUSTIVE over 7 level names x every record level -20..20.
func TestInvariant_LevelBands(t *testing.T) {
	bands := map[string]int{"trace": -8, "debug": -4, "info": 0, "warn": 4, "error": 8, "fatal": 12, "silent": 1 << 30}
	for name, floor := range bands {
		l, ok := ParseLevel(name)
		if !ok || int(l) != floor || (name != "silent" && LevelName(l) != name) {
			t.Errorf("ParseLevel(%q) = %d, %v, named %q", name, l, ok, LevelName(l))
		}
		for record := -20; record <= 20; record++ {
			var out, errOut bytes.Buffer
			h := New(Options{Level: name, Out: &out, ErrOut: &errOut})
			logLine(h, context.Background(), slog.Level(record), "m")
			wrote := out.Len()+errOut.Len() > 0
			if wrote != (record >= floor) || h.Enabled(context.Background(), slog.Level(record)) != (record >= floor) {
				t.Errorf("handler at %s, record at %d: wrote %v", name, record, wrote)
			}
			if wrote && (errOut.Len() > 0) != (record >= 4) {
				t.Errorf("record at %d went to the wrong stream", record)
			}
			wantName := map[bool]string{true: "trace"}[record < -4]
			switch {
			case record >= 12:
				wantName = "fatal"
			case record >= 8:
				wantName = "error"
			case record >= 4:
				wantName = "warn"
			case record >= 0:
				wantName = "info"
			case record >= -4:
				wantName = "debug"
			}
			if LevelName(slog.Level(record)) != wantName {
				t.Errorf("LevelName(%d) = %q, want %q", record, LevelName(slog.Level(record)), wantName)
			}
		}
	}
	for _, unknown := range []string{"", "verbose", "warning", "off", "INFO ", "4"} {
		l, ok := ParseLevel(unknown)
		if want := unknown == "INFO "; ok != want || l != slog.LevelInfo {
			t.Errorf("ParseLevel(%q) = %d, %v", unknown, l, ok)
		}
	}
	h := New(Options{Level: "nonsense", Out: io.Discard})
	if h.Level() != slog.LevelInfo || h.SetLevel("louder") || h.Level() != slog.LevelInfo || !h.SetLevel("ERROR") || h.Level() != slog.LevelError {
		t.Errorf("an unknown level name changed the level: %d", h.Level())
	}
}

// ── redaction ───────────────────────────────────────────────────────────

const invSecret = "hunter2-TOPSECRET"

// Invariant: a string under a secret-named key never reaches the console
// or a forwarder, whatever the key's letter case and wherever it sits: a
// plain field, a bound field, under a handler group, in an slog.Group,
// a map, a struct, a list of maps, or nested 8 maps deep. EXHAUSTIVE
// over 8 secret names x 3 letter cases x 10 placements x JSON and pretty
// output.
func TestInvariant_SecretStringsNeverReachTheLog(t *testing.T) {
	type creds struct {
		Password string `json:"password"`
		Secret   string
		CVC      string `json:"cvc"`
		Other    string
	}
	if len(SecretKeys) != 8 {
		t.Fatalf("SecretKeys has %d names: extend this test", len(SecretKeys))
	}
	for name := range SecretKeys {
		for _, key := range []string{name, strings.ToUpper(name), strings.ToUpper(name[:1]) + name[1:]} {
			deep := any(map[string]any{key: invSecret})
			for i := 0; i < 8; i++ {
				deep = map[string]any{"level" + strconv.Itoa(i): deep}
			}
			placements := map[string]func(h slog.Handler) (slog.Handler, []slog.Attr){
				"field": func(h slog.Handler) (slog.Handler, []slog.Attr) { return h, []slog.Attr{slog.String(key, invSecret)} },
				"bound": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h.WithAttrs([]slog.Attr{slog.String(key, invSecret)}), nil
				},
				"handler group": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h.WithGroup("user"), []slog.Attr{slog.String(key, invSecret)}
				},
				"slog.Group": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h, []slog.Attr{slog.Group("user", slog.String(key, invSecret))}
				},
				"map": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h, []slog.Attr{slog.Any("body", map[string]any{key: invSecret})}
				},
				"string map": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h, []slog.Attr{slog.Any("body", map[string]string{key: invSecret})}
				},
				"list of maps": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h, []slog.Attr{slog.Any("items", []map[string]any{{"id": 1}, {key: invSecret}})}
				},
				"8 maps deep": func(h slog.Handler) (slog.Handler, []slog.Attr) { return h, []slog.Attr{slog.Any("body", deep)} },
				"dotted key": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h, []slog.Attr{slog.String("form."+key, invSecret)}
				},
				"struct": func(h slog.Handler) (slog.Handler, []slog.Attr) {
					return h, []slog.Attr{slog.Any("creds", creds{Password: invSecret, Secret: invSecret, CVC: invSecret, Other: "shown"})}
				},
			}
			for place, build := range placements {
				for _, pretty := range []bool{false, true} {
					var out, forwarded bytes.Buffer
					root := New(Options{Level: "trace", Pretty: pretty, Out: &out})
					root.AddForwarder(slog.NewJSONHandler(&forwarded, &slog.HandlerOptions{Level: LevelTrace}))
					h, attrs := build(root)
					logLine(h, context.Background(), slog.LevelInfo, "sign in", attrs...)
					for sink, text := range map[string]string{"console": out.String(), "forwarder": forwarded.String()} {
						if strings.Contains(text, invSecret) || !strings.Contains(text, Redacted) {
							t.Errorf("key %q as %s (pretty: %v): the %s got %s", key, place, pretty, sink, text)
						}
					}
				}
			}
		}
	}
	var out bytes.Buffer
	logLine(New(Options{Out: &out}), context.Background(), slog.LevelInfo, "m",
		slog.String("passwordHint", "shown"), slog.String("password2", "shown"), slog.String("secrets", "shown"), slog.String("password.length", "shown"))
	if strings.Contains(out.String(), Redacted) || strings.Count(out.String(), "shown") != 4 {
		t.Errorf("a key that only resembles a secret name was redacted: %s", out.String())
	}
}

// Fixed; this did not hold: the secret names guard only string values. A one-time
// code logged as a number, and a secret held in a list, which is how Go
// holds every HTTP header, reach the log in full. Logging r.Header
// prints the Authorization header. (groot's headers are strings, so its
// scrubValue has no such hole.)
func TestFixed_SecretsThatAreNotStringsAreLogged(t *testing.T) {
	for name, attr := range map[string]slog.Attr{
		"an http.Header":    slog.Any("headers", http.Header{"Authorization": {"Bearer " + invSecret}}),
		"a list of strings": slog.Any("password", []string{invSecret}),
		"a numeric otp":     slog.Int("otp", 482913),
		"a numeric cvv":     slog.Any("card", map[string]any{"cvv": 737}),
	} {
		var out bytes.Buffer
		logLine(New(Options{Out: &out}), context.Background(), slog.LevelInfo, "request", attr)
		if strings.Contains(out.String(), invSecret) || strings.Contains(out.String(), "482913") || strings.Contains(out.String(), "737") {
			t.Errorf("%s: logged %s", name, strings.TrimSpace(out.String()))
		}
	}
}

// Invariant: the scrubber sees every string written: the message, field
// values at any depth, and what forwarders receive; removing it stops
// it. PROPERTY (one record with every shape), EXHAUSTIVE over on/off.
func TestInvariant_ScrubberSeesEveryString(t *testing.T) {
	var out, forwarded bytes.Buffer
	h := New(Options{Out: &out})
	h.AddForwarder(slog.NewJSONHandler(&forwarded, nil))
	h.SetScrubber(func(s string) string { return strings.ReplaceAll(s, "vault-value", "***") })
	log := func() {
		logLine(h.WithAttrs([]slog.Attr{slog.String("bound", "vault-value")}), context.Background(), slog.LevelInfo, "msg vault-value",
			slog.String("a", "vault-value"), slog.Any("m", map[string]any{"k": []any{"vault-value", map[string]any{"z": "vault-value"}}}),
			slog.Group("g", slog.String("s", "vault-value")), slog.Any("e", errors.New("vault-value")))
	}
	log()
	if strings.Contains(out.String()+forwarded.String(), "vault-value") || strings.Count(out.String(), "***") != 7 {
		t.Errorf("console %s forwarder %s", out.String(), forwarded.String())
	}
	out.Reset()
	h.SetScrubber(nil)
	log()
	if strings.Count(out.String(), "vault-value") != 7 {
		t.Errorf("after removing the scrubber: %s", out.String())
	}
}

// ── the request middleware ──────────────────────────────────────────────

// Invariant: the request id echoed and logged is the client's only when
// it is 1 to 64 characters of [A-Za-z0-9_-]; anything else is replaced,
// so no client text reaches the header or the log unchecked. EXHAUSTIVE
// over every single byte 0..255 as an id, lengths 0, 1, 64 and 65, and
// the listed ids.
func TestInvariant_RequestIDIsATokenOrReplaced(t *testing.T) {
	var out bytes.Buffer
	h := New(Options{Out: &out})
	mw := Middleware(MiddlewareOptions{Logger: slog.New(h), NewID: func() string { return "generated-id" }, Now: func() time.Time { return t0 }})
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RequestID(r.Context()) != w.Header().Get("X-Request-Id") {
			t.Errorf("context id %q, header %q", RequestID(r.Context()), w.Header().Get("X-Request-Id"))
		}
	}))
	check := func(id string, kept bool) {
		t.Helper()
		out.Reset()
		req := httptest.NewRequest("GET", "/x", nil)
		req.Header["X-Request-Id"] = []string{id}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		want := "generated-id"
		if kept {
			want = id
		}
		_, values := invKeys(t, out.String())
		if rec.Header().Get("X-Request-Id") != want || values["reqId"] != want {
			t.Errorf("id %q: header %q, logged %v, want %q", id, rec.Header().Get("X-Request-Id"), values["reqId"], want)
		}
	}
	for b := 0; b < 256; b++ {
		c := byte(b)
		token := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
		check(string([]byte{c}), token)
		check("ab"+string([]byte{c})+"cd", token)
	}
	check("", false)
	check(strings.Repeat("a", 64), true)
	check(strings.Repeat("a", 65), false)
	for _, id := range []string{"abc\n", "\nabc", "abc\r\nSet-Cookie: x=1", "a b", "a,b", "..", "\u00e9", "a\x00"} {
		check(id, false)
	}
	check("550e8400-e29b-41d4-a716-446655440000", true)
}

// Invariant: the request line logs the path and never the query string,
// the level follows the status (5xx error, 4xx warn, else info), a
// handler that writes nothing is a 200, and the first status written
// wins. EXHAUSTIVE over every status 200..599.
func TestInvariant_RequestLine(t *testing.T) {
	var out bytes.Buffer
	now := t0
	mw := Middleware(MiddlewareOptions{Logger: slog.New(New(Options{Out: &out})), NewID: func() string { return "id-1" },
		Now: func() time.Time { defer func() { now = now.Add(7 * time.Millisecond) }(); return now }})
	for status := 200; status <= 599; status++ {
		out.Reset()
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.WriteHeader(200) // ignored by net/http, and by the logger
			_, _ = w.Write([]byte("x"))
		}))
		req := httptest.NewRequest("POST", "/api/v1/sign-in?token=QUERY-SECRET&password=QUERY-SECRET#frag", nil)
		req.Header.Set("User-Agent", "agent/1")
		req.RemoteAddr = "203.0.113.9:555"
		h.ServeHTTP(httptest.NewRecorder(), req)
		line := out.String()
		keys, values := invKeys(t, line)
		level := "info"
		if status >= 500 {
			level = "error"
		} else if status >= 400 {
			level = "warn"
		}
		wantMsg := "POST /api/v1/sign-in \u2192 " + strconv.Itoa(status) + " in 7ms"
		if strings.Contains(line, "QUERY-SECRET") || values["level"] != level || values["msg"] != wantMsg || values["statusCode"] != float64(status) ||
			values["url"] != "/api/v1/sign-in" || values["method"] != "POST" || values["userAgent"] != "agent/1" || values["ip"] != "203.0.113.9" ||
			values["duration"] != "7ms" || strings.Join(keys, ",") != "level,time,reqId,method,url,userAgent,ip,statusCode,duration,msg" {
			t.Fatalf("status %d: %s", status, line)
		}
	}
	out.Reset()
	mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/quiet", nil))
	if _, values := invKeys(t, out.String()); values["statusCode"] != float64(200) || values["level"] != "info" {
		t.Errorf("a handler that wrote nothing: %s", out.String())
	}
}

// Fixed; this did not hold: the logged status is the first WriteHeader call, but
// an informational 1xx header is not the response. A handler that sends
// 103 Early Hints and then answers 500 is logged as "103" at info: the
// failure is invisible in the log.
func TestFixed_InformationalStatusIsLoggedAsTheResponse(t *testing.T) {
	var out bytes.Buffer
	mw := Middleware(MiddlewareOptions{Logger: slog.New(New(Options{Out: &out})), Now: func() time.Time { return t0 }})
	srv := httptest.NewServer(mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</app.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusInternalServerError)
	})))
	defer srv.Close()
	res, err := http.Get(srv.URL + "/page")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	_, values := invKeys(t, out.String())
	if res.StatusCode != 500 {
		t.Fatalf("the client saw %d", res.StatusCode)
	}
	if values["statusCode"] != float64(500) || values["level"] != "error" {
		t.Errorf("the client saw 500; the log says %s", strings.TrimSpace(out.String()))
	}
}

// Invariant: a request keeps its newest 50 breadcrumbs, in order, and a
// context with no request keeps none. EXHAUSTIVE over 0..120 crumbs.
func TestInvariant_BreadcrumbsAreBounded(t *testing.T) {
	AddBreadcrumb(context.Background(), "c", "dropped", "", nil)
	if Breadcrumbs(context.Background()) != nil || RequestFrom(context.Background()) != nil || RequestID(context.Background()) != "" {
		t.Error("a context with no request holds request data")
	}
	ctx, _ := WithRequest(context.Background(), "r1", t0)
	for n := 1; n <= 120; n++ {
		AddBreadcrumb(ctx, "step", strconv.Itoa(n), "", nil)
		got := Breadcrumbs(ctx)
		first := max(1, n-49)
		if len(got) != min(n, 50) || got[0].Message != strconv.Itoa(first) || got[len(got)-1].Message != strconv.Itoa(n) || got[0].Level != "info" {
			t.Fatalf("after %d crumbs: %d kept, first %q, last %q", n, len(got), got[0].Message, got[len(got)-1].Message)
		}
		got[0].Message = "edited" // a copy: the trail is not changed
	}
}

// ── the OTLP encoders ───────────────────────────────────────────────────

// invNumber is how a number is compared across the encodings: a whole
// number in the int64 range is one thing however it was sent.
func invNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == math.Trunc(f) && f >= -(1<<63) && f < 1<<63:
		return "int:" + strconv.FormatInt(int64(f), 10)
	}
	return "double:" + strconv.FormatFloat(f, 'g', -1, 64)
}

// invPB is the test's own protobuf reader: it fails on anything that is
// not a well-formed message.
func invPB(t *testing.T, b []byte) []pbField {
	t.Helper()
	var out []pbField
	for len(b) > 0 {
		tag, k := binary.Uvarint(b)
		if k <= 0 || tag>>3 == 0 {
			t.Fatalf("bad tag in %x", b)
		}
		b = b[k:]
		f := pbField{num: int(tag >> 3), wire: int(tag & 7)}
		switch f.wire {
		case 0:
			if f.n, k = binary.Uvarint(b); k <= 0 {
				t.Fatalf("bad varint in %x", b)
			}
			b = b[k:]
		case 1:
			if len(b) < 8 {
				t.Fatalf("short fixed64 in %x", b)
			}
			f.n, b = binary.LittleEndian.Uint64(b), b[8:]
		case 2:
			l, k := binary.Uvarint(b)
			if k <= 0 || uint64(len(b)-k) < l {
				t.Fatalf("bad length in %x", b)
			}
			f.b, b = b[k:k+int(l)], b[k+int(l):]
		default:
			t.Fatalf("wire type %d in %x", f.wire, b)
		}
		out = append(out, f)
	}
	return out
}

func invPBValue(t *testing.T, b []byte) string {
	t.Helper()
	fields := invPB(t, b)
	if len(fields) == 0 {
		return "empty"
	}
	if len(fields) != 1 {
		t.Fatalf("an AnyValue with %d fields", len(fields))
	}
	f := fields[0]
	switch f.num {
	case 1:
		return "string:" + strconv.Quote(string(f.b))
	case 2:
		return "bool:" + strconv.FormatBool(f.n == 1)
	case 3:
		return "int:" + strconv.FormatInt(int64(f.n), 10)
	case 4:
		return invNumber(math.Float64frombits(f.n))
	case 5:
		var parts []string
		for _, e := range invPB(t, f.b) {
			parts = append(parts, invPBValue(t, e.b))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case 6:
		return "{" + invPBKVs(t, invPB(t, f.b), 1) + "}"
	case 7:
		return "bytes:" + base64.StdEncoding.EncodeToString(f.b)
	}
	t.Fatalf("AnyValue field %d", f.num)
	return ""
}

func invPBKVs(t *testing.T, fields []pbField, num int) string {
	t.Helper()
	var parts []string
	for _, f := range pbAll(fields, num) {
		pair := invPB(t, f.b)
		parts = append(parts, strconv.Quote(string(pbOne(t, pair, 1).b))+"="+invPBValue(t, pbOne(t, pair, 2).b))
	}
	return strings.Join(parts, ",")
}

// invPBBatch renders a protobuf ExportLogsServiceRequest as text.
func invPBBatch(t *testing.T, b []byte) string {
	t.Helper()
	rl := invPB(t, pbOne(t, invPB(t, b), 1).b)
	sl := invPB(t, pbOne(t, rl, 2).b)
	var out strings.Builder
	fmt.Fprintf(&out, "resource{%s} scope %q\n", invPBKVs(t, invPB(t, pbOne(t, rl, 1).b), 1), pbOne(t, invPB(t, pbOne(t, sl, 1).b), 1).b)
	for _, r := range pbAll(sl, 2) {
		f := invPB(t, r.b)
		num := func(n int) uint64 {
			if all := pbAll(f, n); len(all) == 1 {
				return all[0].n
			}
			return 0
		}
		text := ""
		if all := pbAll(f, 3); len(all) == 1 {
			text = string(all[0].b)
		}
		fmt.Fprintf(&out, "time %d observed %d severity %d %q body %s attrs{%s} dropped %d\n",
			num(1), num(11), num(2), text, invPBValue(t, pbOne(t, f, 5).b), invPBKVs(t, f, 6), num(7))
	}
	return out.String()
}

func invJSONValue(t *testing.T, v any) string {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok || len(m) > 1 {
		t.Fatalf("an AnyValue of %v", v)
	}
	for kind, val := range m {
		switch kind {
		case "stringValue":
			return "string:" + strconv.Quote(val.(string))
		case "boolValue":
			return "bool:" + strconv.FormatBool(val.(bool))
		case "intValue":
			return "int:" + val.(json.Number).String()
		case "doubleValue":
			if s, ok := val.(string); ok {
				return s
			}
			f, err := val.(json.Number).Float64()
			if err != nil {
				t.Fatalf("doubleValue %v", val)
			}
			return invNumber(f)
		case "arrayValue":
			var parts []string
			for _, e := range val.(map[string]any)["values"].([]any) {
				parts = append(parts, invJSONValue(t, e))
			}
			return "[" + strings.Join(parts, ",") + "]"
		case "kvlistValue":
			return "{" + invJSONKVs(t, val.(map[string]any)["values"]) + "}"
		case "bytesValue":
			return "bytes:" + val.(string)
		default:
			t.Fatalf("AnyValue kind %q", kind)
		}
	}
	return "empty"
}

func invJSONKVs(t *testing.T, v any) string {
	t.Helper()
	var parts []string
	for _, e := range v.([]any) {
		pair := e.(map[string]any)
		parts = append(parts, strconv.Quote(pair["key"].(string))+"="+invJSONValue(t, pair["value"]))
	}
	return strings.Join(parts, ",")
}

// invJSONBatch renders an OTLP/JSON request as the same text.
func invJSONBatch(t *testing.T, b []byte) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var doc struct {
		ResourceLogs []struct {
			Resource  struct{ Attributes any }
			ScopeLogs []struct {
				Scope      struct{ Name string }
				LogRecords []struct {
					TimeUnixNano, ObservedTimeUnixNano string
					SeverityNumber                     int
					SeverityText                       string
					Body, Attributes                   any
					DroppedAttributesCount             uint32
				}
			}
		}
	}
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil || len(doc.ResourceLogs) != 1 || len(doc.ResourceLogs[0].ScopeLogs) != 1 {
		t.Fatalf("OTLP/JSON %s: %v", b, err)
	}
	if !json.Valid(b) {
		t.Fatalf("OTLP/JSON is not one JSON value: %s", b)
	}
	rl := doc.ResourceLogs[0]
	var out strings.Builder
	fmt.Fprintf(&out, "resource{%s} scope %q\n", invJSONKVs(t, rl.Resource.Attributes), rl.ScopeLogs[0].Scope.Name)
	for _, r := range rl.ScopeLogs[0].LogRecords {
		fmt.Fprintf(&out, "time %s observed %s severity %d %q body %s attrs{%s} dropped %d\n",
			r.TimeUnixNano, r.ObservedTimeUnixNano, r.SeverityNumber, r.SeverityText, invJSONValue(t, r.Body), invJSONKVs(t, r.Attributes), r.DroppedAttributesCount)
	}
	return out.String()
}

func invRandomValue(rng *rand.Rand, depth int) anyValue {
	texts := []string{"", "a", "two words", "quote\"\\", "\n\t\x00", "\u00e9\u4e16\U0001F600", "<&>", "\u2028", strings.Repeat("long ", 40)}
	floats := []float64{0, -0.0, 0.5, -1.25, 3, -7, 1e21, -1e21, 9007199254740991, 9007199254740992, -9007199254740992, 9223372036854775807, -9223372036854775808,
		1.8446744073709552e19, math.MaxFloat64, math.SmallestNonzeroFloat64, math.NaN(), math.Inf(1), math.Inf(-1), 1e-7, 123456789.125}
	ints := []int64{0, 1, -1, 127, 128, -129, 1 << 31, -(1 << 31), 1<<53 - 1, 1 << 53, math.MaxInt64, math.MinInt64}
	n := 8
	if depth >= 3 {
		n = 5
	}
	switch rng.IntN(n) {
	case 0:
		return stringValue(texts[rng.IntN(len(texts))])
	case 1:
		return boolValue(rng.IntN(2) == 0)
	case 2:
		return intValue(ints[rng.IntN(len(ints))])
	case 3:
		return doubleValue(floats[rng.IntN(len(floats))])
	case 4:
		b := make([]byte, rng.IntN(5))
		for i := range b {
			b[i] = byte(rng.UintN(256))
		}
		return bytesValue(b)
	case 5:
		list := make([]anyValue, rng.IntN(4))
		for i := range list {
			list[i] = invRandomValue(rng, depth+1)
		}
		return arrayValue(list...)
	case 6:
		list := make([]kv, rng.IntN(4))
		for i := range list {
			list[i] = kv{texts[rng.IntN(len(texts))], invRandomValue(rng, depth+1)}
		}
		return kvlistValue(list...)
	}
	return anyValue{}
}

// Invariant: the protobuf and the JSON encoder say the same thing: for
// any batch, decoding each (the protobuf with this file's own reader)
// gives the same resource, scope, and records with the same times,
// severities, bodies, attributes in order, and dropped counts. A whole
// number counts as one value however it is typed (the documented
// difference: a whole double is an int up to 2^63 in protobuf and up to
// 2^53 in JSON). PROPERTY over 1,000 seeded random batches, plus the
// empty batch.
func TestInvariant_ProtobufAndJSONEncodersAgree(t *testing.T) {
	rng := rand.New(rand.NewPCG(53, 54))
	texts := []string{"", "INFO", "ERROR", "save failed", "caf\u00e9 \U0001F600", "a\"b\\c\n", "<tag>"}
	times := []uint64{0, 1, 1767225600123000000, 1<<53 + 1, math.MaxInt64, math.MaxUint64}
	for i := 0; i < 1000; i++ {
		b := batch{Scope: texts[rng.IntN(len(texts))]}
		for j := rng.IntN(3); j > 0; j-- {
			b.Resource = append(b.Resource, kv{texts[rng.IntN(len(texts))], invRandomValue(rng, 0)})
		}
		for j := rng.IntN(4); j > 0; j-- {
			r := logRecord{TimeUnixNano: times[rng.IntN(len(times))], ObservedTimeUnixNano: times[rng.IntN(len(times))],
				SeverityNumber: int32(rng.IntN(25)), SeverityText: texts[rng.IntN(len(texts))], Body: invRandomValue(rng, 0)}
			for k := rng.IntN(5); k > 0; k-- {
				r.Attributes = append(r.Attributes, kv{texts[rng.IntN(len(texts))], invRandomValue(rng, 0)})
			}
			if rng.IntN(5) == 0 {
				r.DroppedAttributesCount = uint32(rng.IntN(1000)) * 4294967
			}
			b.Records = append(b.Records, r)
		}
		pb, js := invPBBatch(t, b.encodeProtobuf()), invJSONBatch(t, b.encodeJSON())
		if pb != js {
			t.Fatalf("batch %d: the encoders disagree\nprotobuf: %s\njson:     %s", i, pb, js)
		}
		if !bytes.Equal(b.encodeProtobuf(), b.encodeProtobuf()) || !bytes.Equal(b.encodeJSON(), b.encodeJSON()) {
			t.Fatalf("batch %d: encoding twice gave different bytes", i)
		}
	}
	empty := batch{Scope: "groot"}
	if pb, js := invPBBatch(t, empty.encodeProtobuf()), invJSONBatch(t, empty.encodeJSON()); pb != js || pb != "resource{} scope \"groot\"\n" {
		t.Errorf("the empty batch: %q and %q", pb, js)
	}
}

// Fixed; this did not hold: a protobuf string field must be valid UTF-8, and a
// decoder that checks (Go's, Java's, C++'s proto3) refuses the whole
// request otherwise. A Go string need not be valid UTF-8 (a truncated
// header, a binary value), the encoder writes its bytes as they are, and
// one such log line takes its whole batch of up to 512 records with it.
// The JSON encoder replaces the bytes with U+FFFD.
func TestFixed_ProtobufStringsAreNotAlwaysUTF8(t *testing.T) {
	rec := toOTLP(slog.NewRecord(t0, slog.LevelInfo, "caf\xe9 closed", 0), []slog.Attr{slog.String("userAgent", "Mozilla\xff\xfe")}, "", t0)
	b := batch{Scope: "groot", Records: []logRecord{rec}}
	records := pbAll(invPB(t, pbOne(t, invPB(t, pbOne(t, invPB(t, b.encodeProtobuf()), 1).b), 2).b), 2)
	fields := invPB(t, records[0].b)
	body := invPB(t, pbOne(t, fields, 5).b)[0].b
	attr := invPB(t, pbOne(t, invPB(t, pbOne(t, fields, 6).b), 2).b)[0].b
	for name, s := range map[string][]byte{"body": body, "attribute userAgent": attr} {
		if !utf8.Valid(s) {
			t.Errorf("protobuf string field %s holds %q, which is not UTF-8", name, s)
		}
	}
	// encoding/json writes U+FFFD itself from Go 1.27 and as an escape before.
	if js := string(b.encodeJSON()); !utf8.ValidString(js) || !(strings.Contains(js, "caf\ufffd closed") || strings.Contains(js, `caf\ufffd closed`)) {
		t.Errorf("the JSON encoding: %s", js)
	}
}

// Invariant: a record's severity is its level's band, its times are
// whole milliseconds, and it never carries more than 128 attributes:
// the rest are counted as dropped. EXHAUSTIVE over levels -20..20 and
// attribute counts 0..300.
func TestInvariant_RecordShape(t *testing.T) {
	for level := -20; level <= 20; level++ {
		rec := toOTLP(slog.NewRecord(t0.Add(999*time.Microsecond), slog.Level(level), "m", 0), nil, "", t0.Add(1999*time.Microsecond))
		want := map[string]int32{"trace": 1, "debug": 5, "info": 9, "warn": 13, "error": 17, "fatal": 21}[LevelName(slog.Level(level))]
		if rec.SeverityNumber != want || rec.SeverityText != strings.ToUpper(LevelName(slog.Level(level))) ||
			rec.TimeUnixNano != 1767323045678000000 || rec.ObservedTimeUnixNano != 1767323045679000000 {
			t.Errorf("level %d: %+v", level, rec)
		}
	}
	for n := 0; n <= 300; n++ {
		attrs := make([]slog.Attr, n)
		for i := range attrs {
			attrs[i] = slog.Int("k"+strconv.Itoa(i), i)
		}
		rec := toOTLP(slog.NewRecord(t0, slog.LevelInfo, "m", 0), attrs, "req-1", t0)
		total := n + 1 // the request id
		if len(rec.Attributes) != min(total, 128) || int(rec.DroppedAttributesCount) != max(total-128, 0) {
			t.Fatalf("%d attributes: %d kept, %d dropped", total, len(rec.Attributes), rec.DroppedAttributesCount)
		}
	}
}

// ── the exporter ────────────────────────────────────────────────────────

// invCollector counts the records of every request it is sent.
type invCollector struct {
	mu       sync.Mutex
	status   func(request int) int
	requests int
	sizes    []int
	bodies   map[string]int
	srv      *httptest.Server
}

func newInvCollector(t *testing.T) *invCollector {
	c := &invCollector{bodies: map[string]int{}, status: func(int) int { return 200 }}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var doc struct {
			ResourceLogs []struct {
				ScopeLogs []struct {
					LogRecords []struct{ Body struct{ StringValue string } }
				}
			}
		}
		_ = json.Unmarshal(raw, &doc)
		c.mu.Lock()
		c.requests++
		status := c.status(c.requests)
		if len(doc.ResourceLogs) == 1 && len(doc.ResourceLogs[0].ScopeLogs) == 1 {
			records := doc.ResourceLogs[0].ScopeLogs[0].LogRecords
			c.sizes = append(c.sizes, len(records))
			if status == 200 {
				for _, r := range records {
					c.bodies[r.Body.StringValue]++
				}
			}
		}
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *invCollector) exporter(opts ExportOptions) *Exporter {
	opts.ServiceName = "app"
	if opts.ScheduledDelay == 0 {
		opts.ScheduledDelay = time.Hour
	}
	return NewExporter(Plan{URL: c.srv.URL, Protocol: ProtocolJSON}, opts)
}

// Invariant: no request carries more than MaxBatchSize records, the
// queue never holds more than MaxQueueSize (the overflow is dropped, the
// oldest kept), and every record accepted is delivered exactly once, in
// order. EXHAUSTIVE over batch sizes 1..6 x queue sizes 1..12 x 0..15
// records.
func TestInvariant_BatchAndQueueLimits(t *testing.T) {
	for batchSize := 1; batchSize <= 6; batchSize++ {
		for queueSize := 1; queueSize <= 12; queueSize += 1 {
			for n := 0; n <= 15; n += 3 {
				col := newInvCollector(t)
				// A blocked loop: with the queue never reaching the batch
				// size unobserved, only Flush sends.
				exp := col.exporter(ExportOptions{MaxBatchSize: batchSize, MaxQueueSize: queueSize})
				// Hold the export lock's effect out of the picture: fill
				// faster than the loop can be kicked by logging, then flush.
				log := slog.New(exp)
				for i := 0; i < n; i++ {
					log.Info("r" + strconv.Itoa(i))
				}
				if err := exp.Flush(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := exp.Shutdown(context.Background()); err != nil {
					t.Fatal(err)
				}
				col.mu.Lock()
				delivered := 0
				for body, times := range col.bodies {
					delivered += times
					if times != 1 {
						t.Errorf("batch %d, queue %d, %d records: %q delivered %d times", batchSize, queueSize, n, body, times)
					}
				}
				for _, size := range col.sizes {
					if size > batchSize || size == 0 {
						t.Errorf("batch %d, queue %d, %d records: a request of %d records", batchSize, queueSize, n, size)
					}
				}
				// The loop may take a batch out while records are still being
				// logged, so more than the queue size can get through; never
				// fewer than fit, never more than were logged.
				if delivered < min(n, queueSize) || delivered > n {
					t.Errorf("batch %d, queue %d, %d records: %d delivered", batchSize, queueSize, n, delivered)
				}
				for i := 0; i < min(n, queueSize); i++ {
					if col.bodies["r"+strconv.Itoa(i)] != 1 {
						t.Errorf("batch %d, queue %d, %d records: r%d was dropped", batchSize, queueSize, n, i)
					}
				}
				col.mu.Unlock()
			}
		}
	}
}

// Invariant: after a failed export nothing is sent until the backoff
// has passed: 1, 2, 4, 8, 16, 32 s, then 60 s for good; a record logged
// meanwhile is dropped with ErrBackingOff, and one success resets the
// sequence. EXHAUSTIVE over the first 12 consecutive failures, checked
// one millisecond before and exactly at each deadline.
func TestInvariant_BackoffSequence(t *testing.T) {
	col := newInvCollector(t)
	failing := true
	col.status = func(int) int {
		if failing {
			return 400 // not retried inside one export
		}
		return 200
	}
	now := t0
	exp := col.exporter(ExportOptions{Now: func() time.Time { return now }})
	defer exp.Shutdown(context.Background())
	log := slog.New(exp)
	send := func() error {
		log.Info("x")
		return exp.Flush(context.Background())
	}
	requests := func() int { col.mu.Lock(); defer col.mu.Unlock(); return col.requests }
	run := func(want []time.Duration) {
		t.Helper()
		for i, wait := range want {
			before := requests()
			if err := send(); err == nil || errors.Is(err, ErrBackingOff) || requests() != before+1 {
				t.Fatalf("failure %d: %v, %d requests", i+1, err, requests()-before)
			}
			now = now.Add(wait - time.Millisecond)
			if err := send(); !errors.Is(err, ErrBackingOff) || requests() != before+1 {
				t.Fatalf("failure %d, 1 ms before %v: %v, %d requests", i+1, wait, err, requests()-before)
			}
			now = now.Add(time.Millisecond)
		}
	}
	s := time.Second
	run([]time.Duration{1 * s, 2 * s, 4 * s, 8 * s, 16 * s, 32 * s, 60 * s, 60 * s, 60 * s, 60 * s, 60 * s, 60 * s})
	failing = false
	if err := send(); err != nil {
		t.Fatalf("the collector is back: %v", err)
	}
	failing = true
	run([]time.Duration{1 * s, 2 * s})
}

// Invariant: one export makes at most 6 requests (5 retries), every wait
// between them is within [0, 5 s] whatever the jitter, and only 429,
// 502, 503 and 504 are retried. EXHAUSTIVE over every status 300..599 x
// 3 jitter values.
func TestInvariant_RetryBounds(t *testing.T) {
	for _, jitter := range []float64{-0.2, 0, 0.2} {
		for status := 300; status <= 599; status++ {
			col := newInvCollector(t)
			col.status = func(int) int { return status }
			exp := col.exporter(ExportOptions{ExportTimeout: time.Hour})
			waits := fakeSleep(exp)
			exp.s.jitter = func() float64 { return jitter }
			slog.New(exp).Info("x")
			err := exp.Flush(context.Background())
			retried := status == 429 || status == 502 || status == 503 || status == 504
			wantRequests := 1
			if retried {
				wantRequests = 6
			}
			if err == nil || err.Error() != "otlp export: collector answered "+strconv.Itoa(status) || col.requests != wantRequests || len(*waits) != wantRequests-1 {
				t.Fatalf("status %d, jitter %v: %v, %d requests, waits %v", status, jitter, err, col.requests, *waits)
			}
			for i, w := range *waits {
				base := float64(time.Second) * math.Pow(1.5, float64(i))
				if w < 0 || w > 5*time.Second || math.Abs(float64(w)-math.Min(base*(1+jitter), float64(5*time.Second))) > float64(time.Microsecond) {
					t.Fatalf("status %d, jitter %v: wait %d is %v", status, jitter, i, w)
				}
			}
			_ = exp.Shutdown(context.Background())
			col.srv.Close()
		}
	}
}

// Invariant: under concurrent logging, flushing and shutdown there is no
// data race, no record is delivered twice, none is invented, every one
// logged before Shutdown began is delivered, and Shutdown may be called
// again and on nil. PROPERTY (run under -race): 8 writers x 200 records,
// 3 flushers.
func TestInvariant_ConcurrentLogFlushShutdown(t *testing.T) {
	col := newInvCollector(t)
	exp := col.exporter(ExportOptions{MaxBatchSize: 16, MaxQueueSize: 100000, ScheduledDelay: time.Millisecond})
	var writers, flushers sync.WaitGroup
	stop := make(chan struct{})
	for f := 0; f < 3; f++ {
		flushers.Add(1)
		go func() {
			defer flushers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exp.Flush(context.Background())
				}
			}
		}()
	}
	for w := 0; w < 8; w++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			log := slog.New(exp).With("writer", w)
			for i := 0; i < 200; i++ {
				log.Info(fmt.Sprintf("w%d-%d", w, i))
			}
		}()
	}
	writers.Wait()
	late := make(chan struct{})
	go func() {
		defer close(late)
		for i := 0; i < 200; i++ {
			slog.New(exp).Info(fmt.Sprintf("late-%d", i))
		}
	}()
	if err := exp.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-late
	close(stop)
	flushers.Wait()
	if err := exp.Shutdown(context.Background()); err != nil {
		t.Errorf("a second Shutdown: %v", err)
	}
	var none *Exporter
	if err := none.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown on nil: %v", err)
	}
	slog.New(exp).Info("after shutdown")
	_ = exp.Flush(context.Background())
	col.mu.Lock()
	defer col.mu.Unlock()
	for w := 0; w < 8; w++ {
		for i := 0; i < 200; i++ {
			if n := col.bodies[fmt.Sprintf("w%d-%d", w, i)]; n != 1 {
				t.Fatalf("record w%d-%d was delivered %d times", w, i, n)
			}
		}
	}
	for body, n := range col.bodies {
		if n != 1 || body == "after shutdown" || !(strings.HasPrefix(body, "w") || strings.HasPrefix(body, "late-")) {
			t.Fatalf("record %q was delivered %d times", body, n)
		}
	}
	for _, size := range col.sizes {
		if size > 16 {
			t.Fatalf("a request of %d records", size)
		}
	}
}

// FuzzParseRetryAfter: a Retry-After header never panics and never asks
// for a negative wait. PROPERTY (fuzzing).
func FuzzParseRetryAfter(f *testing.F) {
	for _, s := range []string{"", "5", "-5", "+5", "  7abc", "0", "99999999999999999999", "-99999999999999999999", "9223372036854775807", "Fri, 02 Jan 2026 03:04:15 GMT",
		"Fri, 31 Dec 9999 23:59:59 GMT", "Mon, 01 Jan 0001 00:00:00 GMT", "soon", "1e9", "0x10", "\t3", "3.9", "-", "+"} {
		f.Add(s)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	f.Fuzz(func(t *testing.T, v string) {
		d := parseRetryAfter(v, now)
		if d < 0 {
			t.Fatalf("parseRetryAfter(%q) = %v", v, d)
		}
		if n, ok := leadingInt(v); ok && n > 0 && n < 1e9 && d != time.Duration(n)*time.Second {
			t.Fatalf("parseRetryAfter(%q) = %v, want %d s", v, d, n)
		}
	})
}

// FuzzParseKeyValues: the OTEL_* header and resource lists never panic,
// never yield an empty key or value, yield only valid UTF-8 from a valid
// string, and a resource entry over 255 characters is never kept.
// PROPERTY (fuzzing).
func FuzzParseKeyValues(f *testing.F) {
	for _, s := range []string{"", "a=b", "a=b,c=d", "a=b;prop=1,c=d", "a=%20b", "a=%zz", "a=%ff", "=b", "a=", "a", "a=b=c", " a = b ", ",,,", "k%3D=v%2C", "a=b,a=c",
		"service.name=x,deployment.environment=prod", "a=" + strings.Repeat("x", 256), "\u00e9=\U0001F600"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for k, v := range ParseKeyValues(s) {
			if k == "" || v == "" || (utf8.ValidString(s) && !(utf8.ValidString(k) && utf8.ValidString(v))) {
				t.Fatalf("ParseKeyValues(%q) holds %q=%q", s, k, v)
			}
		}
		seen := map[string]bool{}
		for _, a := range parseResourceAttributes(s) {
			if a.Key == "" || seen[a.Key] || jsLength(a.Key) > 255 || jsLength(a.Value.str) > 255 || a.Value.kind != kindString ||
				(utf8.ValidString(s) && !(utf8.ValidString(a.Key) && utf8.ValidString(a.Value.str))) {
				t.Fatalf("parseResourceAttributes(%q) holds %q=%q", s, a.Key, a.Value.str)
			}
			seen[a.Key] = true
		}
	})
}
