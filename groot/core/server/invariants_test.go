package server

// Implicit invariants of package server, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it), and a
// TestFixed_ test is an invariant that did not hold when the test was
// written: the code is fixed and the test stays.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/api"
	"github.com/ashiknesin/groot-go/groot/core/config"
)

func invQuiet(t *testing.T) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(old) })
}

func invApp(o Options) *App {
	if o.Env.Origin == "" {
		o.Env = config.Env{Origin: "https://app.example.com", CORSOrigins: []string{"https://other.example.com"}}
	}
	if o.Routes == nil {
		o.Routes = func(rt *api.Router) {
			echo := func(w http.ResponseWriter, r *http.Request) error {
				var in map[string]any
				if err := api.Parse(r, &in); err != nil {
					return err
				}
				return api.Send(w, in)
			}
			rt.Post("/echo", echo)
			rt.Post("/upload", echo)
			rt.Post("/files/{name}", echo)
			rt.Get("/public/info", func(w http.ResponseWriter, r *http.Request) error { return api.Send(w, "public") })
			rt.Get("/boom", func(w http.ResponseWriter, r *http.Request) error { panic("route panic") })
			rt.Mux().HandleFunc("GET /outside/boom", func(http.ResponseWriter, *http.Request) { panic("mux panic") })
			rt.Mux().HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				_, _ = io.WriteString(w, "mcp:"+string(b[:min(len(b), 3)]))
			})
		}
	}
	if o.Fallback == nil {
		o.Fallback = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "spa") })
	}
	if o.Now == nil {
		o.Now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 678e6, time.FixedZone("x", 3600)) }
	}
	return New(o)
}

// Invariant: the probes have four answers and no others; shutting down
// wins over not ready and cannot be undone; the probes answer GET only.
// EXHAUSTIVE over 2 shutdown states x 3 readiness states x 2 probes.
func TestInvariant_ProbeStates(t *testing.T) {
	const ts = `"timestamp":"2026-01-02T02:04:05.678Z"`
	for _, c := range []struct {
		name          string
		readiness     func() string
		shutting      bool
		status        int
		health, ready string
	}{
		{"ready, no check", nil, false, 200, `{"status":"ok",` + ts + `}`, `{"ready":true}`},
		{"ready", func() string { return "" }, false, 200, `{"status":"ok",` + ts + `}`, `{"ready":true}`},
		{"not ready", func() string { return "migrating" }, false, 503, `{"reason":"migrating","status":"not_ready",` + ts + `}`, `{"ready":false,"reason":"migrating"}`},
		{"shutting down, no check", nil, true, 503, `{"status":"shutting_down",` + ts + `}`, `{"ready":false,"reason":"shutting_down"}`},
		{"shutting down", func() string { return "" }, true, 503, `{"status":"shutting_down",` + ts + `}`, `{"ready":false,"reason":"shutting_down"}`},
		{"shutting down and not ready", func() string { return "migrating" }, true, 503, `{"status":"shutting_down",` + ts + `}`, `{"ready":false,"reason":"shutting_down"}`},
	} {
		a := invApp(Options{Readiness: c.readiness})
		if c.shutting {
			a.MarkShuttingDown()
			a.MarkShuttingDown()
		}
		for path, want := range map[string]string{"/health": c.health, "/ready": c.ready} {
			r := call(a, "GET", path, "", nil)
			if r.Code != c.status || strings.TrimSpace(r.Body.String()) != want || r.Header().Get("Content-Type") != "application/json" || r.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s: GET %s = %d %s, want %d %s", c.name, path, r.Code, r.Body, c.status, want)
			}
			if r := call(a, "POST", path, "", nil); r.Code != 200 || r.Body.String() != "spa" {
				t.Errorf("%s: POST %s = %d %s, want the fallback", c.name, path, r.Code, r.Body)
			}
		}
	}
}

// Invariant: every request under /api/ is answered in JSON by the API,
// never by the fallback: an unknown path, and a known path under the
// wrong method, are 404 NOT_FOUND "Cannot METHOD path"; everything
// outside /api/ that no route claims is the fallback's. EXHAUSTIVE over
// 7 methods x 9 paths.
func TestInvariant_APINamespaceNeverFallsThrough(t *testing.T) {
	a := invApp(Options{})
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		for _, path := range []string{"/api/", "/api/v1", "/api/v1/", "/api/v1/nope", "/api/v2/echo", "/api/v1/echo", "/api/v1/echo/", "/api/v1/public/info", "/api/x/../y/z"} {
			r := call(a, method, path, "", nil)
			if r.Code == 301 || r.Code == 307 || r.Code == 308 {
				if !strings.HasPrefix(r.Header().Get("Location"), "/api/") {
					t.Errorf("%s %s redirects to %q", method, path, r.Header().Get("Location"))
				}
				continue
			}
			served := (method == "POST" && path == "/api/v1/echo") || ((method == "GET" || method == "HEAD") && path == "/api/v1/public/info")
			if served {
				if r.Code != 200 {
					t.Errorf("%s %s = %d %s", method, path, r.Code, r.Body)
				}
				continue
			}
			want := `{"error":{"code":"NOT_FOUND","message":"Cannot ` + method + ` ` + path + `"},"success":false}`
			if r.Code != 404 || r.Header().Get("Content-Type") != "application/json" || strings.Contains(r.Body.String(), "spa") {
				t.Errorf("%s %s = %d %s", method, path, r.Code, r.Body)
			}
			if method != "HEAD" && strings.TrimSpace(r.Body.String()) != want {
				t.Errorf("%s %s = %s, want %s", method, path, r.Body, want)
			}
		}
		for _, path := range []string{"/", "/todos", "/apix", "/api.json", "/API/v1/echo", "/healthz", "/ready/x", "/assets/app.js"} {
			if r := call(a, method, path, "", nil); r.Code != 200 || r.Body.String() != "spa" {
				t.Errorf("%s %s = %d %q, want the fallback", method, path, r.Code, r.Body.String())
			}
		}
	}
	bare := New(Options{Env: config.Env{Origin: "https://app.example.com"}})
	if r := call(bare, "GET", "/todos", "", nil); r.Code != 404 {
		t.Errorf("no fallback: GET /todos = %d", r.Code)
	}
	if r := call(bare, "GET", "/api/v1/x", "", nil); r.Code != 404 || !strings.Contains(r.Body.String(), `"code":"NOT_FOUND"`) {
		t.Errorf("no routes: GET /api/v1/x = %d %s", r.Code, r.Body)
	}
}

// Invariant: credentials are allowed only to the app's own origin and
// the listed ones, never together with "*"; an unknown origin gets no
// CORS header at all; an open path answers "*" without credentials to
// everyone; and a response that depends on Origin says Vary: Origin.
// EXHAUSTIVE over 9 origins x 4 paths x 4 request kinds.
func TestInvariant_CORSMatrix(t *testing.T) {
	a := invApp(Options{OpenCORSPaths: []string{"/api/v1/public/*", "/open"}})
	origins := map[string]bool{
		"": false, "https://app.example.com": true, "https://other.example.com": true, "https://evil.example.com": false,
		"https://app.example.com.evil.test": false, "http://app.example.com": false, "https://app.example.com/": false,
		"null": false, "HTTPS://APP.EXAMPLE.COM": false,
	}
	paths := map[string]bool{"/api/v1/echo": false, "/api/v1/public/info": true, "/open": true, "/todos": false}
	kinds := []struct {
		name, method string
		hdr          map[string]string
		preflight    bool
	}{
		{"GET", "GET", nil, false},
		{"POST", "POST", nil, false},
		{"bare OPTIONS", "OPTIONS", nil, false},
		{"preflight", "OPTIONS", map[string]string{"Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type, x-custom"}, true},
	}
	for origin, allowed := range origins {
		for path, open := range paths {
			for _, k := range kinds {
				hdr := map[string]string{}
				for key, v := range k.hdr {
					hdr[key] = v
				}
				if origin != "" {
					hdr["Origin"] = origin
				}
				r := call(a, k.method, path, "{}", hdr)
				h := r.Header()
				where := k.name + " " + path + " from " + origin
				acao, creds := h.Get("Access-Control-Allow-Origin"), h.Get("Access-Control-Allow-Credentials")
				switch {
				case open:
					if acao != "*" || creds != "" {
						t.Errorf("%s: Allow-Origin %q, credentials %q", where, acao, creds)
					}
				case allowed:
					if acao != origin || creds != "true" || !strings.Contains(strings.Join(h.Values("Vary"), ","), "Origin") {
						t.Errorf("%s: Allow-Origin %q, credentials %q, Vary %q", where, acao, creds, h.Values("Vary"))
					}
				default:
					if acao != "" || creds != "" || h.Get("Access-Control-Allow-Methods") != "" || h.Get("Access-Control-Allow-Headers") != "" {
						t.Errorf("%s: CORS headers for an origin that is not allowed: %v", where, h)
					}
					if (origin != "") != strings.Contains(strings.Join(h.Values("Vary"), ","), "Origin") {
						t.Errorf("%s: Vary %q", where, h.Values("Vary"))
					}
				}
				if acao == "*" && creds != "" {
					t.Errorf("%s: credentials with a wildcard origin", where)
				}
				if k.preflight {
					if r.Code != 204 || r.Body.Len() != 0 {
						t.Errorf("%s: %d %q", where, r.Code, r.Body.String())
					}
					if open || allowed {
						if h.Get("Access-Control-Allow-Methods") != "GET,HEAD,PUT,POST,DELETE,PATCH" || h.Get("Access-Control-Allow-Headers") != "content-type, x-custom" {
							t.Errorf("%s: preflight headers %v", where, h)
						}
					}
				} else if r.Code == 204 {
					t.Errorf("%s: answered as a preflight", where)
				}
			}
		}
	}
}

// Invariant: the body limit covers exactly the /api/ paths not listed as
// large: a body at the limit is read, one byte more is 413
// PAYLOAD_TOO_LARGE whether or not its length was declared (a declared
// length is refused before routing, a streamed one when it is read), and listed
// and non-API paths are not limited here. EXHAUSTIVE over 4 sizes x 2
// length declarations x 5 paths.
func TestInvariant_BodyLimitBoundary(t *testing.T) {
	a := invApp(Options{BodyLimitBytes: 64, LargeBodyPaths: []string{"/api/v1/upload", "/api/v1/files/*"}})
	body := func(size int) string { return `{"k":"` + strings.Repeat("x", size-len(`{"k":""}`)) + `"}` }
	for _, size := range []int{63, 64, 65, 4096} {
		for _, declared := range []bool{true, false} {
			for path, limited := range map[string]bool{"/api/v1/echo": true, "/api/v1/upload": false, "/api/v1/files/a.bin": false, "/api/v1/uploadx": true, "/mcp": false} {
				req := httptest.NewRequest("POST", path, strings.NewReader(body(size)))
				if !declared {
					req.ContentLength = -1
				}
				rec := httptest.NewRecorder()
				a.ServeHTTP(rec, req)
				var env struct{ Error struct{ Code string } }
				_ = json.Unmarshal(rec.Body.Bytes(), &env)
				tooBig := limited && size > 64
				if path == "/api/v1/uploadx" && !declared {
					tooBig = false // no route reads the body: a 404
				}
				if tooBig != (rec.Code == 413 && env.Error.Code == "PAYLOAD_TOO_LARGE") {
					t.Errorf("%d bytes (declared: %v) to %s: %d %s", size, declared, path, rec.Code, rec.Body)
				}
				if !tooBig && path != "/api/v1/uploadx" && rec.Code != 200 {
					t.Errorf("%d bytes (declared: %v) to %s: %d %s", size, declared, path, rec.Code, rec.Body)
				}
			}
		}
	}
	def := invApp(Options{})
	for size, want := range map[int]int{api.MaxBodyBytes: 200, api.MaxBodyBytes + 1: 413} {
		if r := call(def, "POST", "/api/v1/echo", body(size), nil); r.Code != want {
			t.Errorf("default limit, %d bytes: %d", size, r.Code)
		}
	}
}

// Fixed; this did not hold: one condition, a body over the limit, has two
// different error messages depending on whether the client declared
// Content-Length ("Request body too large") or streamed the body
// ("request body is larger than 1 MB", which is also untrue when
// BodyLimitBytes is not 1 MiB: here it is 64 bytes).
func TestFixed_OversizedBodyHasTwoMessages(t *testing.T) {
	a := invApp(Options{BodyLimitBytes: 64})
	send := func(declared bool) string {
		req := httptest.NewRequest("POST", "/api/v1/echo", strings.NewReader(`{"k":"`+strings.Repeat("x", 100)+`"}`))
		if !declared {
			req.ContentLength = -1
		}
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		return strings.TrimSpace(rec.Body.String())
	}
	if declared, streamed := send(true), send(false); declared != streamed {
		t.Errorf("declared length: %s\nstreamed:        %s", declared, streamed)
	}
}

// Invariant: a panic anywhere under the handler is a 500 JSON envelope
// that says nothing of the cause. EXHAUSTIVE over the two places a
// handler can live.
func TestInvariant_PanicsBecomeTheEnvelope(t *testing.T) {
	invQuiet(t)
	a := invApp(Options{})
	for _, path := range []string{"/api/v1/boom", "/outside/boom"} {
		r := call(a, "GET", path, "", nil)
		if r.Code != 500 || strings.TrimSpace(r.Body.String()) != `{"error":{"code":"INTERNAL_ERROR","message":"Internal server error"},"success":false}` {
			t.Errorf("GET %s = %d %s", path, r.Code, r.Body)
		}
	}
}

// Invariant: Wrap runs outermost first, around CORS, the body limit and
// the routes. EXHAUSTIVE (one ordering).
func TestInvariant_WrapOrder(t *testing.T) {
	var trail []string
	tag := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				trail = append(trail, name+" in")
				next.ServeHTTP(w, r)
				trail = append(trail, name+" out")
			})
		}
	}
	a := invApp(Options{Wrap: []func(http.Handler) http.Handler{tag("first"), tag("second")}})
	for _, c := range []struct {
		method, path string
		hdr          map[string]string
	}{{"GET", "/health", nil}, {"POST", "/api/v1/echo", nil}, {"OPTIONS", "/api/v1/echo", map[string]string{"Origin": "https://evil.test", "Access-Control-Request-Method": "POST"}}} {
		trail = nil
		call(a, c.method, c.path, "{}", c.hdr)
		if got := strings.Join(trail, ", "); got != "first in, second in, second out, first out" {
			t.Errorf("%s %s: %s", c.method, c.path, got)
		}
	}
}

// Invariant: MatchPath is exact unless the pattern ends in "*", which
// matches every path with that prefix. EXHAUSTIVE over 6 patterns x 8
// paths.
func TestInvariant_MatchPath(t *testing.T) {
	paths := []string{"/a", "/a/", "/a/b", "/ab", "/A", "", "/", "/a*"}
	for pattern, want := range map[string]string{
		"/a":   "/a",
		"/a/*": "/a/ /a/b",
		"/a*":  "/a /a/ /a/b /ab /a*",
		"*":    "/a /a/ /a/b /ab /A  / /a*",
		"":     "",
		"/":    "/",
	} {
		var got []string
		for _, p := range paths {
			if MatchPath([]string{pattern}, p) {
				got = append(got, p)
			}
			if MatchPath(nil, p) || MatchPath([]string{}, p) {
				t.Errorf("an empty list matched %q", p)
			}
			if MatchPath([]string{"/zzz", pattern}, p) != MatchPath([]string{pattern}, p) {
				t.Errorf("pattern %q, path %q: another entry changed the answer", pattern, p)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("pattern %q matches %q, want %q", pattern, strings.Join(got, " "), want)
		}
	}
}
