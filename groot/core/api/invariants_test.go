package api

// Implicit invariants of package api, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY samples generated inputs with a fixed seed (evidence), and a
// TestFixed_ test is an invariant that did not hold when the test was
// written: the code is fixed and the test stays.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// jsISO is Date.prototype.toISOString, written from the ECMAScript
// definition (days-from-epoch to civil date, expanded years outside
// 0..9999) without package time, as the oracle for the property tests.
func jsISO(ms int64) string {
	days := ms / 86_400_000
	rem := ms % 86_400_000
	if rem < 0 {
		rem += 86_400_000
		days--
	}
	z := days + 719468
	era := z / 146097
	if z < 0 {
		era = (z - 146096) / 146097
	}
	doe := z - era*146097
	yoe := (doe - doe/1460 + doe/36524 - doe/146096) / 365
	y := yoe + era*400
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	d := doy - (153*mp+2)/5 + 1
	m := mp + 3
	if m > 12 {
		m -= 12
	}
	if m <= 2 {
		y++
	}
	year := fmt.Sprintf("%04d", y)
	if y < 0 {
		year = fmt.Sprintf("-%06d", -y)
	} else if y > 9999 {
		year = fmt.Sprintf("+%06d", y)
	}
	return fmt.Sprintf("%s-%02d-%02dT%02d:%02d:%02d.%03dZ", year, m, d,
		rem/3_600_000, rem/60_000%60, rem/1000%60, rem%1000)
}

// Invariant: api.Time marshals a Unix-milliseconds value exactly as
// JavaScript's new Date(ms).toISOString() does, at the edges of the
// four-digit-year range. EXHAUSTIVE over the listed edge values.
func TestInvariant_TimeEdgesMatchToISOString(t *testing.T) {
	for _, c := range []struct {
		ms   int64
		want string
	}{
		{0, `"1970-01-01T00:00:00.000Z"`},
		{1, `"1970-01-01T00:00:00.001Z"`},
		{-1, `"1969-12-31T23:59:59.999Z"`},
		{999, `"1970-01-01T00:00:00.999Z"`},
		{-1000, `"1969-12-31T23:59:59.000Z"`},
		{951782400000, `"2000-02-29T00:00:00.000Z"`},
		{1767323045678, `"2026-01-02T03:04:05.678Z"`},
		{4107542399999, `"2100-02-28T23:59:59.999Z"`},
		{253402300799999, `"9999-12-31T23:59:59.999Z"`},
		{-62167219200000, `"0000-01-01T00:00:00.000Z"`},
		{-62135596800000, `"0001-01-01T00:00:00.000Z"`},
	} {
		got, err := json.Marshal(MillisTime(c.ms))
		if err != nil || string(got) != c.want {
			t.Errorf("MillisTime(%d) = %s, %v; want %s", c.ms, got, err, c.want)
		}
		if oracle := `"` + jsISO(c.ms) + `"`; oracle != c.want {
			t.Errorf("the test's own oracle gives %s for %d, want %s", oracle, c.ms, c.want)
		}
	}
}

// Invariant: for every millisecond of the years 0000..9999, api.Time and
// JSTime give toISOString's text, and reading it back gives the same
// millisecond. PROPERTY (100,000 seeded samples plus every ms of two
// leap-day boundaries).
func TestInvariant_TimeMatchesToISOStringAndRoundTrips(t *testing.T) {
	const lo, hi = -62167219200000, 253402300799999
	rng := rand.New(rand.NewPCG(1, 2))
	check := func(ms int64) {
		want := jsISO(ms)
		got, _ := MillisTime(ms).MarshalJSON()
		if string(got) != `"`+want+`"` {
			t.Fatalf("MillisTime(%d) = %s, want %q", ms, got, want)
		}
		if s := JSTime(time.UnixMilli(ms)); s != want {
			t.Fatalf("JSTime(%d) = %q, want %q", ms, s, want)
		}
		if ms < -62135596800000 {
			return // year 0000: time.Time's own JSON reader refuses it
		}
		var back Time
		if err := json.Unmarshal(got, &back); err != nil || back.UnixMilli() != ms {
			t.Fatalf("round trip of %d: %v, %v", ms, back.UnixMilli(), err)
		}
	}
	for i := 0; i < 100_000; i++ {
		check(lo + rng.Int64N(hi-lo+1))
	}
	for _, mid := range []int64{951782400000, 4107542400000} { // 2000-02-29, 2100-03-01
		for ms := mid - 1500; ms <= mid+1500; ms++ {
			check(ms)
		}
	}
}

// Fixed; this did not hold: a date past the year 9999 (or before the year 0) does
// not marshal as toISOString writes it. JavaScript expands the year to a
// sign and six digits; api.Time writes five digits, or "-0001".
func TestFixed_TimeOutsideFourDigitYears(t *testing.T) {
	for _, c := range []struct {
		ms   int64
		want string
	}{
		{253402300800000, `"+010000-01-01T00:00:00.000Z"`},
		{8640000000000000, `"+275760-09-13T00:00:00.000Z"`}, // the last Date JavaScript has
		{-62167219200001, `"-000001-12-31T23:59:59.999Z"`},
	} {
		got, _ := json.Marshal(MillisTime(c.ms))
		if string(got) != c.want {
			t.Errorf("MillisTime(%d) = %s, want %s (new Date(%d).toISOString())", c.ms, got, c.want, c.ms)
		}
	}
}

// Invariant: Scan of a Unix-milliseconds column is MillisTime, and only
// int64 and NULL scan. EXHAUSTIVE over the driver value kinds.
func TestInvariant_TimeScan(t *testing.T) {
	var got Time
	if err := got.Scan(int64(1767323045678)); err != nil || JSTime(got.Time) != "2026-01-02T03:04:05.678Z" {
		t.Errorf("Scan(int64) = %v, %v", got, err)
	}
	if err := got.Scan(nil); err != nil || !got.IsZero() {
		t.Errorf("Scan(nil) = %v, %v", got, err)
	}
	for _, v := range []any{"2026-01-02", []byte("1"), float64(1), true, time.Now()} {
		if err := got.Scan(v); err == nil {
			t.Errorf("Scan(%T) was accepted", v)
		}
	}
}

// Invariant: the envelopes have exactly these bytes, keys in this order,
// with these headers, whatever the payload. EXHAUSTIVE over the writers.
func TestInvariant_EnvelopeBytes(t *testing.T) {
	type write func(w http.ResponseWriter)
	r := httptest.NewRequest("GET", "/x", nil)
	for _, c := range []struct {
		name   string
		write  write
		status int
		body   string
	}{
		{"OK", func(w http.ResponseWriter) { OK(w, 200, map[string]int{"b": 2, "a": 1}) }, 200, `{"data":{"a":1,"b":2},"success":true}` + "\n"},
		{"OK nil", func(w http.ResponseWriter) { OK(w, 200, nil) }, 200, `{"data":null,"success":true}` + "\n"},
		{"Send", func(w http.ResponseWriter) { _ = Send(w, []int{}) }, 200, `{"data":[],"success":true}` + "\n"},
		{"Created", func(w http.ResponseWriter) { _ = Created(w, "x") }, 201, `{"data":"x","success":true}` + "\n"},
		{"Fail", func(w http.ResponseWriter) { Fail(w, 418, "TEAPOT", "no") }, 418, `{"error":{"code":"TEAPOT","message":"no"},"success":false}` + "\n"},
		{"WriteError", func(w http.ResponseWriter) { WriteError(w, r, NotFound("Todo not found")) }, 404, `{"error":{"code":"NOT_FOUND","message":"Todo not found"},"success":false}` + "\n"},
		{"WriteError details", func(w http.ResponseWriter) {
			WriteError(w, r, Fields{"title": {"Title is required"}}.Err())
		}, 400, `{"error":{"code":"VALIDATION_ERROR","details":{"title":["Title is required"]},"message":"Validation failed"},"success":false}` + "\n"},
		{"Raw", func(w http.ResponseWriter) { Raw(w, 200, map[string]bool{"ready": true}) }, 200, `{"ready":true}` + "\n"},
	} {
		rec := httptest.NewRecorder()
		c.write(rec)
		if rec.Code != c.status || rec.Body.String() != c.body {
			t.Errorf("%s: %d %q, want %d %q", c.name, rec.Code, rec.Body.String(), c.status, c.body)
		}
		if ct, cc := rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"); ct != "application/json" || cc != "no-store" {
			t.Errorf("%s: headers %q %q", c.name, ct, cc)
		}
	}
	rec := httptest.NewRecorder()
	if err := NoContent(rec); err != nil || rec.Code != 204 || rec.Body.Len() != 0 {
		t.Errorf("NoContent: %d %q %v", rec.Code, rec.Body.String(), err)
	}
}

// Invariant: whatever text an error carries, the error envelope is one
// JSON object that decodes back to the same code and message. PROPERTY.
func TestInvariant_ErrorEnvelopeRoundTrips(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	alphabet := []rune("ab \"\\\n\r\t<>&'\u2028\u00e9\U0001F600\x00{}[]:,")
	text := func() string {
		n := rng.IntN(12)
		out := make([]rune, n)
		for i := range out {
			out[i] = alphabet[rng.IntN(len(alphabet))]
		}
		return string(out)
	}
	for i := 0; i < 2000; i++ {
		code, msg := text(), text()
		rec := httptest.NewRecorder()
		Fail(rec, 400, code, msg)
		var got struct {
			Success *bool `json:"success"`
			Error   struct{ Code, Message string }
		}
		body := rec.Body.String()
		dec := json.NewDecoder(strings.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil || got.Success == nil || *got.Success || got.Error.Code != code || got.Error.Message != msg {
			t.Fatalf("Fail(%q, %q) decoded to %+v, %v", code, msg, got, err)
		}
		if strings.Count(body, "\n") != 1 || !strings.HasSuffix(body, "\n") {
			t.Fatalf("Fail(%q, %q) wrote more than one line", code, msg)
		}
	}
}

// Invariant: Fields is groot's {field: [messages]} shape: messages in the
// order added, fields in sorted order on every encoding, and Err is nil
// exactly when nothing was added. PROPERTY (encoding repeated 200 times
// over a 40-field map, whose iteration order Go randomises).
func TestInvariant_FieldsShapeAndOrder(t *testing.T) {
	if err := (Fields{}).Err(); err != nil {
		t.Errorf("empty Fields: %v", err)
	}
	f := Fields{}
	f.Add("title", "Title is required")
	f.Add("title", "Too short")
	f.Add("global", "Nope")
	raw, _ := json.Marshal(f.Err().(*Error).Details)
	if string(raw) != `{"global":["Nope"],"title":["Title is required","Too short"]}` {
		t.Errorf("details = %s", raw)
	}
	e := Invalid("a.0", "bad").(*Error)
	if raw, _ := json.Marshal(e.Details); e.Status != 400 || e.Code != "VALIDATION_ERROR" || e.Message != "Validation failed" || string(raw) != `{"a.0":["bad"]}` {
		t.Errorf("Invalid = %+v %s", e, raw)
	}

	big := Fields{}
	for i := 0; i < 40; i++ {
		big.Add("f"+strconv.Itoa(i), "m")
	}
	first := ""
	for i := 0; i < 200; i++ {
		rec := httptest.NewRecorder()
		WriteError(rec, httptest.NewRequest("POST", "/", nil), big.Err())
		if i == 0 {
			first = rec.Body.String()
		} else if rec.Body.String() != first {
			t.Fatalf("encoding %d differs:\n%s\n%s", i, rec.Body.String(), first)
		}
	}
}

// Invariant: every HTTP status 100..599 derives a code made of A-Z, 0-9
// and single underscores, and the statuses groot names derive its names.
// EXHAUSTIVE over the statuses.
func TestInvariant_StatusCodeIsTotal(t *testing.T) {
	shape := regexp.MustCompile(`^[A-Z0-9]+(_[A-Z0-9]+)*$`)
	for status := 100; status <= 599; status++ {
		e := NewError(status, "", "")
		if !shape.MatchString(e.Code) {
			t.Errorf("status %d: code %q", status, e.Code)
		}
		if e.Status != status {
			t.Errorf("status %d became %d", status, e.Status)
		}
		if http.StatusText(status) != "" && e.Message != http.StatusText(status) {
			t.Errorf("status %d: message %q", status, e.Message)
		}
	}
	for status, want := range map[int]string{
		400: "BAD_REQUEST", 401: "UNAUTHORIZED", 403: "FORBIDDEN", 404: "NOT_FOUND", 409: "CONFLICT",
		418: "I_M_A_TEAPOT", 429: "TOO_MANY_REQUESTS", 203: "NON_AUTHORITATIVE_INFORMATION", 599: "HTTP_599",
	} {
		if got := NewError(status, "", "x").Code; got != want {
			t.Errorf("status %d: code %q, want %q", status, got, want)
		}
	}
}

// invQuiet keeps the 5xx log lines of a test out of the test output.
func invQuiet(t *testing.T) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(old) })
}

type invWrapped struct{ err error }

func (w invWrapped) Error() string { return "wrapped: " + w.err.Error() }
func (w invWrapped) Unwrap() error { return w.err }

// Invariant: every error a handler can return maps to one status and
// code, through any wrapping. EXHAUSTIVE over the kinds AsError knows.
func TestInvariant_ErrorMappingIsTotal(t *testing.T) {
	unique := errors.New("constraint failed: UNIQUE constraint failed: users.email (2067)")
	for _, c := range []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{"api error", Forbidden("no"), 403, "FORBIDDEN", "no"},
		{"wrapped api error", fmt.Errorf("ctx: %w", Conflict("taken")), 409, "CONFLICT", "taken"},
		{"twice wrapped", invWrapped{invWrapped{BadRequest("bad")}}, 400, "BAD_REQUEST", "bad"},
		{"too many", TooManyRequests("slow"), 429, "RATE_LIMIT_EXCEEDED", "slow"},
		{"unauthorized", Unauthorized("who"), 401, "UNAUTHORIZED", "who"},
		{"no rows", sql.ErrNoRows, 404, "NOT_FOUND", "Not found"},
		{"wrapped no rows", fmt.Errorf("load: %w", sql.ErrNoRows), 404, "NOT_FOUND", "Not found"},
		{"unique", unique, 409, "CONFLICT", "Already exists"},
		{"wrapped unique", fmt.Errorf("insert: %w", unique), 409, "CONFLICT", "Already exists"},
		{"anything else", errors.New("disk on fire"), 500, "INTERNAL_ERROR", "Internal server error"},
		{"io", io.ErrUnexpectedEOF, 500, "INTERNAL_ERROR", "Internal server error"},
		{"internal", Internal(errors.New("secret cause")), 500, "INTERNAL_ERROR", "Internal server error"},
	} {
		e := AsError(c.err)
		if e.Status != c.status || e.Code != c.code || e.Message != c.message {
			t.Errorf("%s: %d %s %q, want %d %s %q", c.name, e.Status, e.Code, e.Message, c.status, c.code, c.message)
		}
	}
}

// Invariant: the cause of a 5xx (or of a UNIQUE conflict) never reaches
// the response body. PROPERTY over generated cause texts.
func TestInvariant_ServerErrorsNeverLeakTheCause(t *testing.T) {
	invQuiet(t)
	rng := rand.New(rand.NewPCG(5, 6))
	for i := 0; i < 500; i++ {
		secret := fmt.Sprintf("cause-%d-%d", i, rng.Uint64())
		for _, err := range []error{
			errors.New(secret),
			Internal(errors.New(secret)),
			fmt.Errorf("UNIQUE constraint failed: %s", secret),
			fmt.Errorf("outer %s: %w", secret, io.EOF),
		} {
			rec := httptest.NewRecorder()
			WriteError(rec, httptest.NewRequest("GET", "/", nil), err)
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("%v leaked: %s", err, rec.Body.String())
			}
		}
		rec := httptest.NewRecorder()
		Handle(func(http.ResponseWriter, *http.Request) error { panic(secret) }).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != 500 || strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("panic leaked: %d %s", rec.Code, rec.Body.String())
		}
	}
}

type invBody struct {
	Name string   `json:"name"`
	Age  int      `json:"age"`
	Tags []string `json:"tags"`
	On   bool     `json:"on"`
}

func invPost(body string) *http.Request {
	return httptest.NewRequest("POST", "/", strings.NewReader(body))
}

// Invariant: Parse and Decode draw the size line at the same byte: a body
// of exactly MaxBodyBytes is read, one more byte is refused (413
// PAYLOAD_TOO_LARGE from Parse, ErrBodyTooLarge from Decode), whether the
// extra bytes are JSON or padding. EXHAUSTIVE over the boundary sizes.
func TestInvariant_BodySizeBoundary(t *testing.T) {
	for _, c := range []struct {
		size int
		ok   bool
	}{{MaxBodyBytes - 1, true}, {MaxBodyBytes, true}, {MaxBodyBytes + 1, false}, {MaxBodyBytes + 2, false}, {2 * MaxBodyBytes, false}} {
		for _, pad := range []string{" ", "x"} {
			body := `{"name":"` + strings.Repeat(pad, c.size-len(`{"name":""}`)) + `"}`
			if pad == " " {
				body = `{"name":"a"}` + strings.Repeat(" ", c.size-len(`{"name":"a"}`))
			}
			var p, d invBody
			perr, derr := Parse(invPost(body), &p), Decode(invPost(body), &d)
			if c.ok {
				if perr != nil || derr != nil {
					t.Errorf("size %d pad %q: Parse %v, Decode %v", c.size, pad, perr, derr)
				}
				continue
			}
			e, _ := perr.(*Error)
			if e == nil || e.Status != 413 || e.Code != "PAYLOAD_TOO_LARGE" || e.Message != "request body is larger than 1 MB" {
				t.Errorf("size %d pad %q: Parse %v", c.size, pad, perr)
			}
			if !errors.Is(derr, ErrBodyTooLarge) {
				t.Errorf("size %d pad %q: Decode %v", c.size, pad, derr)
			}
		}
	}
}

// Invariant: Parse is groot's parseBody on every kind of body: blank is
// {}, unknown fields are ignored, a repeated key keeps its last value,
// anything that is not one JSON value is 400 "Invalid JSON body", and a
// wrongly typed field is a field error under its dotted path.
// EXHAUSTIVE over the listed body kinds.
func TestInvariant_ParseBodyKinds(t *testing.T) {
	type want struct {
		status  int
		code    string
		message string
		details string
		name    string
	}
	for body, w := range map[string]want{
		"":                           {},
		" \n\t ":                     {},
		`{}`:                         {},
		`{"name":"a"}`:               {name: "a"},
		`{"name":"a","nope":1}`:      {name: "a"},
		`{"name":"a","name":"b"}`:    {name: "b"},
		`{"name":"a"} `:              {name: "a"},
		`{"name":"a"} x`:             {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		`{"name":"a"}{"name":"b"}`:   {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		`{"name":`:                   {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		`{name:"a"}`:                 {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		`[]`:                         {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		`"text"`:                     {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		"\xff":                       {400, "VALIDATION_ERROR", "Invalid JSON body", "null", ""},
		`{"name":1}`:                 {400, "VALIDATION_ERROR", "Validation failed", `{"name":["Invalid input: expected string, received number"]}`, ""},
		`{"age":"1"}`:                {400, "VALIDATION_ERROR", "Validation failed", `{"age":["Invalid input: expected number, received string"]}`, ""},
		`{"tags":{}}`:                {400, "VALIDATION_ERROR", "Validation failed", `{"tags":["Invalid input: expected array, received object"]}`, ""},
		`{"on":"yes"}`:               {400, "VALIDATION_ERROR", "Validation failed", `{"on":["Invalid input: expected boolean, received string"]}`, ""},
		`{"name":["a"]}`:             {400, "VALIDATION_ERROR", "Validation failed", `{"name":["Invalid input: expected string, received array"]}`, ""},
		`{"name":"a","tags":"x"}`:    {400, "VALIDATION_ERROR", "Validation failed", `{"tags":["Invalid input: expected array, received string"]}`, ""},
		`{"name":"\ud83d\ude00 ok"}`: {name: "\U0001F600 ok"},
	} {
		var out invBody
		err := Parse(invPost(body), &out)
		if w.status == 0 {
			if err != nil || out.Name != w.name {
				t.Errorf("%q: %v, name %q; want name %q", body, err, out.Name, w.name)
			}
			continue
		}
		e, _ := err.(*Error)
		if e == nil {
			t.Errorf("%q: accepted as %+v", body, out)
			continue
		}
		details, _ := json.Marshal(e.Details)
		if e.Status != w.status || e.Code != w.code || e.Message != w.message || string(details) != w.details {
			t.Errorf("%q: %d %s %q %s; want %d %s %q %s", body, e.Status, e.Code, e.Message, details, w.status, w.code, w.message, w.details)
		}
	}
}

// A wrongly typed item of a list is a field error. Its key is what
// encoding/json reports: the item ("tags.1", as zod's path reads) from
// Go 1.27, the list ("tags") before it.
func TestInvariant_ParseWrongItemType(t *testing.T) {
	var out invBody
	e, _ := Parse(invPost(`{"tags":["a",2]}`), &out).(*Error)
	if e == nil || e.Status != 400 || e.Code != "VALIDATION_ERROR" || e.Message != "Validation failed" {
		t.Fatalf("Parse = %+v", e)
	}
	details, _ := json.Marshal(e.Details)
	if got := string(details); got != `{"tags.1":["Invalid input: expected string, received number"]}` &&
		got != `{"tags":["Invalid input: expected string, received number"]}` {
		t.Errorf("details %s", got)
	}
}

// Fixed; this did not hold: a field error names the received JSON type as
// JavaScript (zod) does, "boolean". For true or false Parse says "bool",
// Go's name, although it says "boolean" when a boolean is the expected
// type; and a fractional number where an integer is wanted reads
// "received number 1.5".
func TestFixed_ParseReceivedType(t *testing.T) {
	for body, want := range map[string]string{
		`{"name":true}`: `{"name":["Invalid input: expected string, received boolean"]}`,
		`{"age":false}`: `{"age":["Invalid input: expected number, received boolean"]}`,
		`{"age":1.5}`:   `{"age":["Invalid input: expected number, received number"]}`,
	} {
		var out invBody
		e, _ := Parse(invPost(body), &out).(*Error)
		if e == nil {
			t.Errorf("%s: accepted", body)
			continue
		}
		if details, _ := json.Marshal(e.Details); string(details) != want {
			t.Errorf("%s: details %s, want %s", body, details, want)
		}
	}
}

// Fixed; this did not hold: Decode, whose error reads "body is not valid JSON for
// this request", accepts a body that is not one JSON value: it reads the
// first value and ignores what follows. Parse refuses the same bodies.
func TestFixed_DecodeIgnoresTrailingData(t *testing.T) {
	for _, body := range []string{`{"name":"a"} x`, `{"name":"a"}{"name":"b"}`, `{"name":"a"}]`} {
		var out invBody
		if err := Decode(invPost(body), &out); err == nil {
			t.Errorf("Decode accepted %q as %+v", body, out)
		}
	}
}

type invValidated struct {
	Name string `json:"name"`
	err  error
}

func (v *invValidated) Validate() error { return v.err }

// Invariant: Parse runs Validate on every accepted body, the blank one
// and the body-less request included, and turns a plain error into a 400
// VALIDATION_ERROR. EXHAUSTIVE over body presence and error kind.
func TestInvariant_ParseAlwaysValidates(t *testing.T) {
	noBody := httptest.NewRequest("POST", "/", nil)
	noBody.Body = nil
	for name, r := range map[string]func() *http.Request{
		"nil body": func() *http.Request { return noBody },
		"blank":    func() *http.Request { return invPost("") },
		"object":   func() *http.Request { return invPost(`{"name":"a"}`) },
	} {
		if err := Parse(r(), &invValidated{}); err != nil {
			t.Errorf("%s, valid: %v", name, err)
		}
		e, _ := Parse(r(), &invValidated{err: errors.New("Nope")}).(*Error)
		if e == nil || e.Status != 400 || e.Code != "VALIDATION_ERROR" || e.Message != "Nope" {
			t.Errorf("%s, plain error: %+v", name, e)
		}
		e, _ = Parse(r(), &invValidated{err: Invalid("name", "Name is required")}).(*Error)
		if details, _ := json.Marshal(e.Details); e == nil || string(details) != `{"name":["Name is required"]}` {
			t.Errorf("%s, field error: %+v", name, e)
		}
		e, _ = Parse(r(), &invValidated{err: Forbidden("no")}).(*Error)
		if e == nil || e.Status != 403 {
			t.Errorf("%s, api error: %+v", name, e)
		}
	}
}

// FuzzParse: Parse never panics, answers only nil, 400 or 413, accepts
// nothing that is not blank or one JSON value, and Decode refuses every
// body Parse refuses as malformed JSON. PROPERTY (fuzzing).
func FuzzParse(f *testing.F) {
	for _, s := range []string{``, ` `, `{}`, `{"name":"a"}`, `{"name":1}`, `{"tags":[1]}`, `[`, `null`, `{"age":1e400}`,
		`{"name":"a"} x`, "\xff\xfe", `{"name":"\ud800"}`, `{"age":-0}`, `{"on":null,"tags":null}`, `{"a":{"a":{"a":{}}}}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		var out invBody
		err := Parse(httptest.NewRequest("POST", "/", bytes.NewReader(raw)), &out)
		blank := strings.TrimSpace(string(raw)) == ""
		if err == nil {
			if !blank && !json.Valid(raw) {
				t.Fatalf("Parse accepted %q", raw)
			}
			return
		}
		e, ok := err.(*Error)
		if !ok || (e.Status != 400 && e.Status != 413) || e.Code == "" || e.Message == "" {
			t.Fatalf("Parse(%q) = %#v", raw, err)
		}
		if blank {
			t.Fatalf("Parse refused the blank body %q: %v", raw, err)
		}
		if e.Message == "Invalid JSON body" && !json.Valid(raw) {
			var d invBody
			if Decode(httptest.NewRequest("POST", "/", bytes.NewReader(raw)), &d) == nil {
				t.Fatalf("Decode accepted %q, which is not one JSON value", raw)
			}
		}
	})
}

// Invariant: every registered pattern answers its own method and path and
// nothing else, a group's "/" is the group's bare prefix, and path values
// reach the handler. EXHAUSTIVE over 6 methods x 14 paths.
func TestInvariant_RouterMatchesOnlyWhatWasRegistered(t *testing.T) {
	mux := http.NewServeMux()
	rt := NewRouter(mux).Group("/api/v1")
	if rt.Prefix() != "/api/v1" || rt.Mux() != mux {
		t.Fatalf("prefix %q", rt.Prefix())
	}
	hit := func(name string) HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			return Send(w, name+":"+r.PathValue("id")+r.PathValue("rest"))
		}
	}
	todos := rt.Group("/todos")
	todos.Get("/", hit("list"))
	todos.Post("/", hit("create"))
	todos.Get("/{id}", hit("get"))
	todos.Put("/{id}", hit("put"))
	todos.Patch("/{id}", hit("patch"))
	todos.Delete("/{id}", hit("delete"))
	todos.Get("/{id}/notes", hit("notes"))
	rt.Delete("/folders/{rest...}", hit("folder"))
	rt.Handle("/any", hit("any"))

	want := map[string]string{
		"GET /api/v1/todos":            "list:",
		"POST /api/v1/todos":           "create:",
		"GET /api/v1/todos/7":          "get:7",
		"PUT /api/v1/todos/7":          "put:7",
		"PATCH /api/v1/todos/7":        "patch:7",
		"DELETE /api/v1/todos/7":       "delete:7",
		"GET /api/v1/todos/7/notes":    "notes:7",
		"DELETE /api/v1/folders/a":     "folder:a",
		"DELETE /api/v1/folders/a/b/c": "folder:a/b/c",
		"DELETE /api/v1/folders/":      "folder:",
		"GET /api/v1/any":              "any:",
		"POST /api/v1/any":             "any:",
		"PUT /api/v1/any":              "any:",
		"PATCH /api/v1/any":            "any:",
		"DELETE /api/v1/any":           "any:",
		"HEAD /api/v1/any":             "any:",
		"HEAD /api/v1/todos":           "list:", // ServeMux: GET also serves HEAD
		"HEAD /api/v1/todos/7":         "get:7",
		"HEAD /api/v1/todos/7/notes":   "notes:7",
	}
	methods := []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}
	paths := []string{"/api/v1/todos", "/api/v1/todos/", "/api/v1/todos/7", "/api/v1/todos/7/", "/api/v1/todos/7/notes",
		"/api/v1/todos/7/notes/x", "/api/v1/folders/a", "/api/v1/folders/a/b/c", "/api/v1/folders/", "/api/v1/any",
		"/api/v1/any/x", "/api/v1", "/todos", "/"}
	for _, m := range methods {
		for _, p := range paths {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(m, p, nil))
			exp, registered := want[m+" "+p]
			if !registered {
				if rec.Code == 200 {
					t.Errorf("%s %s reached a handler: %s", m, p, rec.Body.String())
				}
				continue
			}
			var got struct{ Data string }
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != 200 || (m != "HEAD" && got.Data != exp) {
				t.Errorf("%s %s = %d %q, want %q", m, p, rec.Code, rec.Body.String(), exp)
			}
		}
	}
}

// Invariant: middleware runs router first, then group, then route, and a
// group never sees middleware added to its parent afterwards or to a
// sibling. EXHAUSTIVE over the five registrations below.
func TestInvariant_MiddlewareOrderAndIsolation(t *testing.T) {
	tag := func(name string) Middleware {
		return func(next HandlerFunc) HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) error {
				w.Header().Add("X-Trail", name)
				return next(w, r)
			}
		}
	}
	mux := http.NewServeMux()
	root := NewRouter(mux)
	root.Use(tag("root1"), tag("root2"))
	a := root.Group("/a", tag("a"))
	b := root.Group("/b", tag("b"))
	root.Use(tag("late"))
	aa := a.Group("/a", tag("aa"))
	end := func(w http.ResponseWriter, r *http.Request) error { return NoContent(w) }
	a.Get("/x", end, tag("route"))
	b.Get("/x", end)
	aa.Get("/x", end, tag("r1"), tag("r2"))
	root.Get("/x", end)
	c := root.Group("/c")
	c.Get("/x", end)

	for path, want := range map[string]string{
		"/a/x":   "root1,root2,a,route",
		"/b/x":   "root1,root2,b",
		"/a/a/x": "root1,root2,a,aa,r1,r2",
		"/x":     "root1,root2,late",
		"/c/x":   "root1,root2,late",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := strings.Join(rec.Header().Values("X-Trail"), ","); rec.Code != 204 || got != want {
			t.Errorf("%s: %d, trail %q, want %q", path, rec.Code, got, want)
		}
	}
}

// Invariant: a handler's outcome becomes exactly one response: its error
// as the envelope, a panic as a 500, and http.ErrAbortHandler passes
// through to the server. EXHAUSTIVE over the outcomes.
func TestInvariant_HandleOutcomes(t *testing.T) {
	invQuiet(t)
	run := func(h HandlerFunc) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		Handle(h).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		return rec
	}
	if rec := run(func(w http.ResponseWriter, r *http.Request) error { return NotFound("Todo not found") }); rec.Code != 404 ||
		rec.Body.String() != `{"error":{"code":"NOT_FOUND","message":"Todo not found"},"success":false}`+"\n" {
		t.Errorf("error: %d %s", rec.Code, rec.Body.String())
	}
	if rec := run(func(w http.ResponseWriter, r *http.Request) error { panic("boom") }); rec.Code != 500 ||
		rec.Body.String() != `{"error":{"code":"INTERNAL_ERROR","message":"Internal server error"},"success":false}`+"\n" {
		t.Errorf("panic: %d %s", rec.Code, rec.Body.String())
	}
	if rec := run(func(w http.ResponseWriter, r *http.Request) error { var m map[string]int; m["x"] = 1; return nil }); rec.Code != 500 {
		t.Errorf("runtime panic: %d", rec.Code)
	}
	for name, h := range map[string]http.Handler{
		"Handle":    Handle(func(http.ResponseWriter, *http.Request) error { panic(http.ErrAbortHandler) }),
		"Recoverer": Recoverer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })),
	} {
		func() {
			defer func() {
				if v := recover(); v != http.ErrAbortHandler {
					t.Errorf("%s: recovered %v, want ErrAbortHandler to pass through", name, v)
				}
			}()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
		}()
	}
	rec := httptest.NewRecorder()
	Recoverer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || rec.Body.String() != `{"error":{"code":"INTERNAL_ERROR","message":"Internal server error"},"success":false}`+"\n" {
		t.Errorf("Recoverer: %d %s", rec.Code, rec.Body.String())
	}
}

// Invariant: a state-changing request passes SameOrigin only when the
// browser says same-origin or none, or, with no Sec-Fetch-Site, when
// Origin names this host or is absent; safe methods always pass.
// EXHAUSTIVE over 7 methods x 6 Sec-Fetch-Site values x 6 Origin values.
func TestInvariant_SameOriginTable(t *testing.T) {
	sites := map[string]bool{"same-origin": true, "none": true, "same-site": false, "cross-site": false, "SAME-ORIGIN": false}
	origins := map[string]bool{"http://app.test": true, "https://app.test": true, "http://evil.test": false,
		"null": false, "http://app.test.evil.test": false, "http://app.test:81": false}
	for _, method := range []string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"} {
		safe := method == "GET" || method == "HEAD" || method == "OPTIONS"
		for site, siteOK := range sites {
			for origin, originOK := range origins {
				for _, withSite := range []bool{true, false} {
					for _, withOrigin := range []bool{true, false} {
						r := httptest.NewRequest(method, "http://app.test/x", nil)
						want := true
						if withOrigin {
							r.Header.Set("Origin", origin)
							want = originOK
						}
						if withSite {
							r.Header.Set("Sec-Fetch-Site", site)
							want = siteOK
						}
						if safe {
							want = true
						}
						if got := SameOrigin(r); got != want {
							t.Errorf("%s site=%q(%v) origin=%q(%v) = %v, want %v", method, site, withSite, origin, withOrigin, got, want)
						}
					}
				}
			}
		}
	}
}

// Invariant: X-Forwarded-For is believed only from a trusted peer, and
// then the client is the rightmost hop that is not a trusted proxy (the
// leftmost readable hop when all are). EXHAUSTIVE over 2 peers x every
// list of up to 4 hops drawn from 5 kinds of hop (2 x 781 requests).
func TestInvariant_ClientAddressNeverBelievesAnUntrustedPeer(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	type hop struct {
		text    string
		addr    string // "" when unreadable
		trusted bool
	}
	hops := []hop{
		{"10.0.0.7", "10.0.0.7", true},
		{" fd00::9 ", "fd00::9", true},
		{"203.0.113.5", "203.0.113.5", false},
		{"::ffff:198.51.100.2", "198.51.100.2", false},
		{"garbage", "", false},
	}
	var lists [][]hop
	var build func(prefix []hop, n int)
	build = func(prefix []hop, n int) {
		lists = append(lists, append([]hop(nil), prefix...))
		if n == 0 {
			return
		}
		for _, h := range hops {
			build(append(prefix, h), n-1)
		}
	}
	build(nil, 4)
	if len(lists) != 781 {
		t.Fatalf("built %d lists", len(lists))
	}
	for _, peer := range []struct {
		remote, addr string
		trusted      bool
	}{{"10.1.2.3:5555", "10.1.2.3", true}, {"192.0.2.44:5555", "192.0.2.44", false}} {
		for _, list := range lists {
			texts := make([]string, len(list))
			for i, h := range list {
				texts[i] = h.text
			}
			want := peer.addr
			if peer.trusted {
				leftmost := ""
				found := false
				for i := len(list) - 1; i >= 0 && !found; i-- {
					if list[i].addr == "" {
						continue
					}
					leftmost = list[i].addr
					if !list[i].trusted {
						want, found = list[i].addr, true
					}
				}
				if !found && leftmost != "" {
					want = leftmost
				}
			}
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = peer.remote
			if len(texts) > 0 {
				r.Header.Set("X-Forwarded-For", strings.Join(texts, ","))
			}
			if got := ClientAddress(r, trusted); got != want {
				t.Errorf("peer %s, X-Forwarded-For %q: %q, want %q", peer.remote, texts, got, want)
			}
		}
	}
}

// Invariant: RateLimitKey is idempotent, gives an IPv4-mapped address its
// IPv4 key, and gives two IPv6 addresses one key exactly when they share
// a /64. PROPERTY over seeded random addresses.
func TestInvariant_RateLimitKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.5":          "203.0.113.5",
		"::ffff:203.0.113.5":   "203.0.113.5",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2::":       "2001:db8:1:2::/64",
		"fe80::1%eth0":         "fe80::/64",
		"::1":                  "::/64",
		"not an address":       "not an address",
		"":                     "",
	} {
		if got := RateLimitKey(in); got != want {
			t.Errorf("RateLimitKey(%q) = %q, want %q", in, got, want)
		}
	}
	rng := rand.New(rand.NewPCG(7, 8))
	for i := 0; i < 20_000; i++ {
		var a, b [16]byte
		for j := range a {
			a[j] = byte(rng.UintN(256))
		}
		b = a
		b[rng.IntN(16)] ^= 1 << rng.UintN(8)
		ka, kb := RateLimitKey(netip.AddrFrom16(a).String()), RateLimitKey(netip.AddrFrom16(b).String())
		if bytes.Equal(a[:8], b[:8]) != (ka == kb) {
			t.Fatalf("%v and %v: keys %q and %q", netip.AddrFrom16(a), netip.AddrFrom16(b), ka, kb)
		}
		if again := RateLimitKey(ka); again != ka {
			t.Fatalf("RateLimitKey(%q) = %q: not idempotent", ka, again)
		}
		v4 := netip.AddrFrom4([4]byte(a[:4])).String()
		if RateLimitKey(v4) != v4 || RateLimitKey("::ffff:"+v4) != v4 {
			t.Fatalf("IPv4 %s: %q, %q", v4, RateLimitKey(v4), RateLimitKey("::ffff:"+v4))
		}
	}
}
