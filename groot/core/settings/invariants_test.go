package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/api"
	"github.com/ashiknesin/groot-go/groot/core/kv"
	"github.com/ashiknesin/groot-go/groot/core/schema"
	"github.com/ashiknesin/groot-go/groot/core/sqlitedb"
)

// The settings service's implicit invariants. Each comment names the
// level: EXHAUSTIVE (the whole finite domain), PROPERTY (generated inputs:
// evidence, not proof) or a literal case.

const invStamp = `"metadata":{"updatedAt":"2026-03-04T05:06:07.890Z"}`

// A value comes back as the JSON that went in: numbers keep every digit
// (no float round trip), object keys keep their order, only insignificant
// space is dropped and <, > and & are written as \u escapes.
func TestInvariantValueRoundTripsAsSent(t *testing.T) {
	h := newServer(t)
	for sent, want := range map[string]string{
		`1`:                                    `1`,
		`1.0`:                                  `1.0`,
		`1e2`:                                  `1e2`,
		`-0`:                                   `-0`,
		`12345678901234567890`:                 `12345678901234567890`,
		`0.1000000000000000055511151231257827`: `0.1000000000000000055511151231257827`,
		`true`:                                 `true`,
		`null`:                                 `null`,
		`""`:                                   `""`,
		`"é 😀 \u0000 \n"`:                      `"é 😀 \u0000 \n"`,
		`"<b>&</b>"`:                           `"\u003cb\u003e\u0026\u003c/b\u003e"`,
		`[]`:                                   `[]`,
		`{}`:                                   `{}`,
		` { "b" : 1 , "a" : [ 1 , 2 ] } `:      `{"b":1,"a":[1,2]}`,
		`{"value":{"key":"inner"}}`:            `{"value":{"key":"inner"}}`,
	} {
		put := h.do(t, "PUT", "/api/v1/settings/k", `{"value":`+sent+`}`)
		wantBody := `{"key":"k","value":` + want + `,` + invStamp + `}`
		if put.status != 200 || string(put.body.Data) != wantBody {
			t.Errorf("PUT %s = %d %s, want %s", sent, put.status, put.raw, wantBody)
		}
		get := h.do(t, "GET", "/api/v1/settings/k", "")
		if get.status != 200 || string(get.body.Data) != wantBody {
			t.Errorf("GET after PUT %s = %d %s, want %s", sent, get.status, get.raw, wantBody)
		}
	}
	// No value at all is not the same as null: the field is left out.
	put := h.do(t, "PUT", "/api/v1/settings/k", `{}`)
	if want := `{"key":"k",` + invStamp + `}`; string(put.body.Data) != want {
		t.Errorf("PUT {} = %s, want %s", put.body.Data, want)
	}
}

// PUT is idempotent and replaces the whole setting: the same body twice
// answers the same, and a body without a description drops the old one.
func TestInvariantPutIsIdempotentAndReplaces(t *testing.T) {
	h := newServer(t)
	body := `{"value":{"mode":"dark"},"metadata":{"description":"UI theme"}}`
	first := h.do(t, "PUT", "/api/v1/settings/theme", body)
	second := h.do(t, "PUT", "/api/v1/settings/theme", body)
	want := `{"key":"theme","value":{"mode":"dark"},"metadata":{"description":"UI theme","updatedAt":"2026-03-04T05:06:07.890Z"}}`
	if first.status != 200 || second.status != 200 || string(first.body.Data) != want || string(second.body.Data) != want {
		t.Fatalf("PUT twice = %s then %s", first.raw, second.raw)
	}
	all := h.do(t, "GET", "/api/v1/settings", "")
	if string(all.body.Data) != `[`+want+`]` {
		t.Fatalf("after two PUTs the list is %s", all.body.Data)
	}
	h.now = h.now.Add(time.Hour)
	third := h.do(t, "PUT", "/api/v1/settings/theme", `{"value":1}`)
	if want := `{"key":"theme","value":1,"metadata":{"updatedAt":"2026-03-04T06:06:07.890Z"}}`; string(third.body.Data) != want {
		t.Fatalf("replacing PUT = %s, want %s", third.body.Data, want)
	}
}

// Keys are literal: the LIKE wildcards % and _, a slash, spaces and
// non-ASCII letters name exactly one setting each, and deleting one leaves
// the others.
func TestInvariantKeysAreLiteral(t *testing.T) {
	h := newServer(t)
	keys := []string{"a%", "a_", "ab", "a/b", "a b", "ключ", "a:b", "A%", "%"}
	for i, k := range keys {
		r := h.do(t, "PUT", "/api/v1/settings/"+url.PathEscape(k), fmt.Sprintf(`{"value":%d}`, i))
		if r.status != 200 {
			t.Fatalf("PUT %q = %d %s", k, r.status, r.raw)
		}
	}
	for i, k := range keys {
		r := h.do(t, "GET", "/api/v1/settings/"+url.PathEscape(k), "")
		var got struct {
			Key   string
			Value int
		}
		json.Unmarshal(r.body.Data, &got)
		if r.status != 200 || got.Key != k || got.Value != i {
			t.Errorf("GET %q = %d %s, want value %d", k, r.status, r.raw, i)
		}
	}
	list := func() string {
		var all []struct{ Key string }
		json.Unmarshal(h.do(t, "GET", "/api/v1/settings", "").body.Data, &all)
		names := []string{}
		for _, s := range all {
			names = append(names, s.Key)
		}
		return strings.Join(names, "|")
	}
	if got, want := list(), "%|A%|a b|a%|a/b|a:b|a_|ab|ключ"; got != want {
		t.Fatalf("list = %s, want %s (key order)", got, want)
	}
	for _, k := range []string{"a%", "a_", "%"} {
		if r := h.do(t, "DELETE", "/api/v1/settings/"+url.PathEscape(k), ""); r.status != 204 {
			t.Fatalf("DELETE %q = %d", k, r.status)
		}
	}
	if got, want := list(), "A%|a b|a/b|a:b|ab|ключ"; got != want {
		t.Fatalf("after the deletes the list is %s, want %s", got, want)
	}
	if r := h.do(t, "DELETE", "/api/v1/settings/"+url.PathEscape("a%"), ""); r.status != 404 || r.body.Error.Message != "App Setting 'a%' not found" {
		t.Fatalf("second DELETE = %d %s", r.status, r.raw)
	}
}

// Settings share the kv table but nothing else: rows of other namespaces
// (even ones whose name starts the same) are never listed, read or
// deleted, and a setting never expires.
func TestInvariantSettingsSeeOnlyTheirNamespace(t *testing.T) {
	h := newServer(t)
	ctx := context.Background()
	root := kv.New(h.db, func() time.Time { return h.now })
	root.Set(ctx, "APP_SETTING", "root", 0)
	root.Set(ctx, "APP_SETTINGS:theme", "other namespace", 0)
	root.Set(ctx, "APP_SETTING;theme", "sorts next", 0)
	root.Set(ctx, "theme", "bare", 0)
	h.do(t, "PUT", "/api/v1/settings/theme", `{"value":"dark"}`)

	h.now = h.now.Add(100 * 365 * 24 * time.Hour)
	all := h.do(t, "GET", "/api/v1/settings", "")
	if want := `[{"key":"theme","value":"dark",` + invStamp + `}]`; all.status != 200 || string(all.body.Data) != want {
		t.Fatalf("list = %d %s, want %s", all.status, all.raw, want)
	}
	// The setting is the kv row APP_SETTING:theme, as in groot.
	var row string
	if err := h.db.QueryRow(`SELECT value || '|' || typeof(expires_at) FROM kv WHERE key = 'APP_SETTING:theme'`).Scan(&row); err != nil ||
		row != `{"key":"theme","value":"dark",`+invStamp+`}|null` {
		t.Fatalf("row = %s %v", row, err)
	}
	if r := h.do(t, "DELETE", "/api/v1/settings/theme", ""); r.status != 204 {
		t.Fatalf("DELETE = %d", r.status)
	}
	var left int
	h.db.QueryRow(`SELECT COUNT(*) FROM kv`).Scan(&left)
	if left != 4 {
		t.Fatalf("%d kv rows left, want the 4 that are not settings", left)
	}
}

// POST never overwrites: of 32 concurrent creates of one key exactly one
// is 201 and the rest are 409, and the stored value is the winner's.
func TestInvariantCreateHasOneWinner(t *testing.T) {
	h := newServer(t)
	var created, conflicts atomic.Int32
	var winner atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.do(t, "POST", "/api/v1/settings", fmt.Sprintf(`{"key":"once","value":%d}`, i))
			switch {
			case r.status == 201:
				created.Add(1)
				winner.Store(int32(i))
			case r.status == 409 && r.body.Error.Message == "App Setting 'once' already exists":
				conflicts.Add(1)
			default:
				t.Errorf("POST %d = %d %s", i, r.status, r.raw)
			}
		}()
	}
	wg.Wait()
	if created.Load() != 1 || conflicts.Load() != 31 {
		t.Fatalf("%d created, %d conflicts", created.Load(), conflicts.Load())
	}
	var got struct{ Value int32 }
	json.Unmarshal(h.do(t, "GET", "/api/v1/settings/once", "").body.Data, &got)
	if got.Value != winner.Load() {
		t.Fatalf("stored value %d, the 201 was for %d", got.Value, winner.Load())
	}
}

// Value decodes into the asked type or says why not; it never coerces. A
// missing setting and a setting without a value are both "not there".
func TestInvariantValueDoesNotCoerce(t *testing.T) {
	h := newServer(t)
	svc := New(h.db, Options{Now: func() time.Time { return h.now }})
	ctx := context.Background()
	h.do(t, "PUT", "/api/v1/settings/n", `{"value":10}`)
	h.do(t, "PUT", "/api/v1/settings/s", `{"value":"10"}`)
	h.do(t, "PUT", "/api/v1/settings/big", `{"value":12345678901234567890}`)
	h.do(t, "PUT", "/api/v1/settings/null", `{"value":null}`)
	h.do(t, "PUT", "/api/v1/settings/none", `{}`)

	var n int
	if ok, err := svc.Value(ctx, "n", &n); !ok || err != nil || n != 10 {
		t.Errorf("number into int = %d %v %v", n, ok, err)
	}
	var s string
	if ok, err := svc.Value(ctx, "s", &s); !ok || err != nil || s != "10" {
		t.Errorf("string into string = %q %v %v", s, ok, err)
	}
	n = 7
	if _, err := svc.Value(ctx, "s", &n); err == nil || n != 7 {
		t.Errorf("string into int: err = %v, n = %d; want an error and n untouched", err, n)
	}
	if _, err := svc.Value(ctx, "n", &s); err == nil {
		t.Error("number into string: no error")
	}
	var u uint64
	if ok, err := svc.Value(ctx, "big", &u); !ok || err != nil || u != 12345678901234567890 {
		t.Errorf("big number into uint64 = %d %v %v", u, ok, err)
	}
	if _, err := svc.Value(ctx, "big", &n); err == nil {
		t.Error("a number past int64 into int: no error")
	}
	n = 7
	if ok, err := svc.Value(ctx, "null", &n); !ok || err != nil || n != 7 {
		t.Errorf("null into int = %d %v %v, want ok and n untouched", n, ok, err)
	}
	for _, key := range []string{"none", "missing"} {
		if ok, err := svc.Value(ctx, key, &n); ok || err != nil {
			t.Errorf("Value(%s) = %v %v, want not there", key, ok, err)
		}
	}
}

// Validation errors have groot's {field: [messages]} shape, name every bad
// field, and a refused request writes nothing.
func TestInvariantValidationShapeAndNoWrite(t *testing.T) {
	h := newServer(t)
	cases := []struct {
		method, path, body string
		status             int
		message            string
		details            map[string][]string
	}{
		{"POST", "/api/v1/settings", `{"key":5,"metadata":{"description":7},"value":4}`, 400, "Validation failed", map[string][]string{
			"key":                  {"Invalid input: expected string, received number"},
			"metadata.description": {"Invalid input: expected string, received number"},
		}},
		{"POST", "/api/v1/settings", `{"value":4}`, 400, "Validation failed", map[string][]string{"key": {"Invalid input: expected string, received undefined"}}},
		{"POST", "/api/v1/settings", `{"key":null}`, 400, "Validation failed", map[string][]string{"key": {"Invalid input: expected string, received null"}}},
		{"POST", "/api/v1/settings", `{"key":"   "}`, 400, "Validation failed", map[string][]string{"key": {"Key is required"}}},
		{"POST", "/api/v1/settings", `{"key":"x","metadata":[]}`, 400, "Validation failed", map[string][]string{"metadata": {"Invalid input: expected object, received array"}}},
		{"POST", "/api/v1/settings", `[1]`, 400, "Validation failed", map[string][]string{"global": {"Invalid input: expected object, received array"}}},
		{"POST", "/api/v1/settings", `{`, 400, "Invalid JSON body", nil},
		{"PUT", "/api/v1/settings/x", `{"metadata":"no"}`, 400, "Validation failed", map[string][]string{"metadata": {"Invalid input: expected object, received string"}}},
		{"PUT", "/api/v1/settings/x", `{"metadata":{"description":null}}`, 400, "Validation failed", map[string][]string{"metadata.description": {"Invalid input: expected string, received null"}}},
		{"PUT", "/api/v1/settings/x", `nope`, 400, "Invalid JSON body", nil},
	}
	for _, c := range cases {
		r := h.do(t, c.method, c.path, c.body)
		if r.status != c.status || r.body.Error.Code != "VALIDATION_ERROR" || r.body.Error.Message != c.message ||
			!reflect.DeepEqual(r.body.Error.Details, c.details) {
			t.Errorf("%s %s %s = %d %s", c.method, c.path, c.body, r.status, r.raw)
		}
	}
	var rows int
	h.db.QueryRow(`SELECT COUNT(*) FROM kv`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("refused requests wrote %d rows", rows)
	}
	// POST trims the key; the stored key is the trimmed one.
	r := h.do(t, "POST", "/api/v1/settings", `{"key":"  padded  ","value":3}`)
	if want := `{"key":"padded","value":3,` + invStamp + `}`; r.status != 201 || string(r.body.Data) != want {
		t.Fatalf("padded key = %d %s", r.status, r.raw)
	}
	if r := h.do(t, "POST", "/api/v1/settings", `{"key":"padded"}`); r.status != 409 {
		t.Fatalf("the trimmed key is not the same setting: %d %s", r.status, r.raw)
	}
}

// No call holds a connection while asking for another: 64 goroutines run
// every method against the pool of 8 and all finish.
func TestInvariantNoPoolDeadlockUnder64Goroutines(t *testing.T) {
	h := newServer(t)
	svc := New(h.db, Options{Now: func() time.Time { return h.now }})
	ctx := context.Background()
	done := make(chan error, 64)
	for g := 0; g < 64; g++ {
		go func() {
			key := fmt.Sprintf("k%d", g)
			var v int
			for i := 0; i < 4; i++ {
				calls := []func() error{
					func() error { _, err := svc.Upsert(ctx, key, Input{Value: json.RawMessage(`1`)}); return err },
					func() error { _, err := svc.Get(ctx, key); return err },
					func() error { _, err := svc.Value(ctx, key, &v); return err },
					func() error { _, err := svc.All(ctx); return err },
					func() error {
						_, err := svc.Create(ctx, key, Input{})
						if e, ok := err.(*api.Error); ok && e.Status == 409 {
							return nil
						}
						return err
					},
					func() error { return svc.Delete(ctx, key) },
				}
				for _, call := range calls {
					if err := call(); err != nil {
						done <- err
						return
					}
				}
			}
			done <- nil
		}()
	}
	timeout := time.After(60 * time.Second)
	for g := 0; g < 64; g++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-timeout:
			t.Fatalf("hung: %d of 64 goroutines finished", g)
		}
	}
}

// invDecode reads JSON keeping numbers as their text.
func invDecode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	return v, err
}

// PROPERTY (fuzz): PUT with any body answers 200 or 400, never 5xx; after
// a 200, GET returns the same value the body carried (compared as JSON,
// numbers by their text) and the setting is listed once; after a 400 the
// old setting is untouched.
func FuzzPutBody(f *testing.F) {
	for _, seed := range []string{
		`{"value":1}`, `{}`, ``, ` `, `{"value":null}`, `{"value":{"a":[1,2,{"b":null}]},"metadata":{"description":"d"}}`,
		`{"value":1e400}`, `{"value":12345678901234567890}`, `{"value":"\ud800"}`, `{"value":"\u0000"}`, "{\"value\":\"\xff\"}",
		`{"value":1,"value":2}`, `{"Value":1}`, `{"value":1,"metadata":null}`, `{"metadata":{"description":1}}`, `[`, `null`, `1`, `"s"`,
		`{"value":-0.0}`, `{"value":[[[[[[[[[[]]]]]]]]]]}`, `{"key":"other","value":1}`, `{"value" : "<>&\u2028"}`,
	} {
		f.Add(seed)
	}
	db, err := sqlitedb.Open(filepath.Join(f.TempDir(), "settings.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { db.Close() })
	if _, err := schema.Migrate(db); err != nil {
		f.Fatal(err)
	}
	rt := api.NewRouter(http.NewServeMux()).Group("/api/v1")
	New(db, Options{Now: func() time.Time { return time.UnixMilli(1_700_000_000_000) }}).Register(rt)
	call := func(method, path, body string) (int, []byte) {
		rec := httptest.NewRecorder()
		rt.Mux().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		json.Unmarshal(rec.Body.Bytes(), &env)
		return rec.Code, env.Data
	}
	const sentinel = `{"key":"k","value":"before","metadata":{"updatedAt":"2023-11-14T22:13:20.000Z"}}`
	f.Fuzz(func(t *testing.T, body string) {
		if status, _ := call("PUT", "/api/v1/settings/k", `{"value":"before"}`); status != 200 {
			t.Fatalf("reset = %d", status)
		}
		status, _ := call("PUT", "/api/v1/settings/k", body)
		getStatus, got := call("GET", "/api/v1/settings/k", "")
		switch status {
		case 400:
			if getStatus != 200 || string(got) != sentinel {
				t.Fatalf("a refused PUT %q changed the setting: %d %s", body, getStatus, got)
			}
			return
		case 200:
		default:
			t.Fatalf("PUT %q = %d", body, status)
		}
		var sent struct {
			Value json.RawMessage `json:"value"`
		}
		// The handler accepted the body, so it is a JSON object (or empty).
		if strings.TrimSpace(body) != "" {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(body), &fields); err != nil {
				t.Fatalf("PUT %q was accepted but is not a JSON object: %v", body, err)
			}
			sent.Value = fields["value"]
		}
		var stored struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(got, &stored); err != nil || getStatus != 200 || stored.Key != "k" {
			t.Fatalf("GET after PUT %q = %d %s %v", body, getStatus, got, err)
		}
		if (len(sent.Value) == 0) != (len(stored.Value) == 0) {
			t.Fatalf("PUT %q: sent value %q, stored %q", body, sent.Value, stored.Value)
		}
		if len(sent.Value) > 0 {
			a, errA := invDecode(sent.Value)
			b, errB := invDecode(stored.Value)
			if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("PUT %q: sent %s, GET returned %s (%v, %v)", body, sent.Value, stored.Value, errA, errB)
			}
		}
		_, all := call("GET", "/api/v1/settings", "")
		var list []json.RawMessage
		if err := json.Unmarshal(all, &list); err != nil || len(list) != 1 || string(list[0]) != string(got) {
			t.Fatalf("after PUT %q the list is %s, GET says %s", body, all, got)
		}
	})
}
