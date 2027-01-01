package spa

// Implicit invariants of package spa, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY fuzzes (evidence), and a TestFixed_ test is an invariant that
// did not hold when the test was written: the code is fixed and the test
// stays.

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// invPlain is what each URL of invDist decodes to. The .br files hold a
// marked copy: brotli is not in the standard library, so a br response is
// checked against the stored bytes.
var invPlain = map[string]string{
	"/robots.txt":       "User-agent: *\n",
	"/assets/both.js":   "console.log('plain and packed')",
	"/assets/packed.js": "console.log('packed only, with br')",
	"/assets/gz.css":    "body{margin:0}",
	"/logo.svg":         "<svg xmlns='http://www.w3.org/2000/svg'/>",
}

func invBR(s string) string { return "BR(" + s + ")" }

var invDist = fstest.MapFS{
	"index.html":          {Data: []byte("<html>app</html>")},
	"robots.txt":          {Data: []byte(invPlain["/robots.txt"])},
	"assets/both.js":      {Data: []byte(invPlain["/assets/both.js"])},
	"assets/both.js.gz":   {Data: gz(invPlain["/assets/both.js"])},
	"assets/both.js.br":   {Data: []byte(invBR(invPlain["/assets/both.js"]))},
	"assets/packed.js.gz": {Data: gz(invPlain["/assets/packed.js"])},
	"assets/packed.js.br": {Data: []byte(invBR(invPlain["/assets/packed.js"]))},
	"assets/gz.css.gz":    {Data: gz(invPlain["/assets/gz.css"])},
	"logo.svg.gz":         {Data: gz(invPlain["/logo.svg"])},
}

// invAccepts is RFC 9110's reading of Accept-Encoding for one coding:
// listed (names are case-insensitive) with a weight that is not zero.
func invAccepts(header, coding string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), coding) {
			continue
		}
		for _, p := range fields[1:] {
			k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
			if strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				return err == nil && q > 0
			}
		}
		return true
	}
	return false
}

func invDecode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	switch enc := rec.Header().Get("Content-Encoding"); enc {
	case "":
		return rec.Body.String()
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip body: %v", err)
		}
		b, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("gzip body: %v", err)
		}
		return string(b)
	case "br":
		s, ok := strings.CutPrefix(rec.Body.String(), "BR(")
		if !ok || !strings.HasSuffix(s, ")") {
			t.Fatalf("br body %q is not the stored .br file", rec.Body.String())
		}
		return strings.TrimSuffix(s, ")")
	default:
		t.Fatalf("Content-Encoding %q", enc)
		return ""
	}
}

var invAcceptHeaders = []string{
	"", "gzip", "br", "gzip, br", "br, gzip", "gzip, deflate, br, zstd", "deflate", "identity", "*", "zstd",
	"GZIP", "Br", "gzip;q=1", "gzip;q=0.5, br;q=1.0", "gzip;q=0.001", "br;q=0.9, gzip;q=0.8",
	"gzip;q=0", "gzip; q=0", "gzip ;q=0", "gzip\t;\tq=0", "gzip;q=0.0", "gzip;q=0.00", "gzip;q=0.000",
	"br;q=0", "br;q=0, gzip", "gzip;q=0, br", "gzip;q=0, br;q=0", "br;q=0.0,gzip;q=0.000", "identity;q=0", "*;q=0",
	"x-gzip", "gzipped", "notgzip", "g zip", ", gzip", "gzip,", ",,br,,", "gzip;q=0, identity", "deflate, gzip;q=0.1",
}

// Invariant: whatever Accept-Encoding says, the bytes sent decode (by the
// response's own Content-Encoding) to the original file; a coding is
// used only when the client accepts it with a non-zero weight and the
// stored file exists; Vary: Accept-Encoding is sent exactly when a
// packed copy exists; HEAD sends the same headers and no body.
// EXHAUSTIVE over 39 Accept-Encoding values x 5 files x GET and HEAD.
func TestInvariant_NegotiatedBytesDecodeToTheFile(t *testing.T) {
	h := Handler(invDist, Options{})
	for target, plain := range invPlain {
		name := strings.TrimPrefix(target, "/")
		_, hasGz := invDist[name+".gz"]
		_, hasBr := invDist[name+".br"]
		for _, accept := range invAcceptHeaders {
			for _, method := range []string{"GET", "HEAD"} {
				req := httptest.NewRequest(method, target, nil)
				if accept != "" {
					req.Header.Set("Accept-Encoding", accept)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				enc := rec.Header().Get("Content-Encoding")
				where := method + " " + target + " with Accept-Encoding " + strconv.Quote(accept)
				if rec.Code != 200 {
					t.Errorf("%s: status %d", where, rec.Code)
					continue
				}
				switch enc {
				case "":
				case "gzip":
					if !hasGz || !invAccepts(accept, "gzip") {
						t.Errorf("%s: sent gzip", where)
					}
				case "br":
					if !hasBr || !invAccepts(accept, "br") {
						t.Errorf("%s: sent br", where)
					}
				default:
					t.Errorf("%s: Content-Encoding %q", where, enc)
				}
				if hasBr && invAccepts(accept, "br") && enc != "br" {
					t.Errorf("%s: the client takes br, sent %q", where, enc)
				}
				if hasGz && invAccepts(accept, "gzip") && !(hasBr && invAccepts(accept, "br")) && enc != "gzip" {
					t.Errorf("%s: the client takes gzip, sent %q", where, enc)
				}
				if vary := rec.Header().Get("Vary"); (vary == "Accept-Encoding") != hasGz {
					t.Errorf("%s: Vary %q, packed copy exists: %v", where, vary, hasGz)
				}
				wantCache := "no-cache"
				if strings.HasPrefix(target, "/assets/") {
					wantCache = "public, max-age=31536000, immutable"
				}
				if rec.Header().Get("Cache-Control") != wantCache || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
					t.Errorf("%s: headers %v", where, rec.Header())
				}
				wantType := map[string]string{".txt": "text/plain; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}[filepath.Ext(name)]
				if got := rec.Header().Get("Content-Type"); got != wantType {
					t.Errorf("%s: Content-Type %q, want %q", where, got, wantType)
				}
				if method == "HEAD" {
					if rec.Body.Len() != 0 {
						t.Errorf("%s: a body of %d bytes", where, rec.Body.Len())
					}
					continue
				}
				if got := invDecode(t, rec); got != plain {
					t.Errorf("%s: decodes to %q, want %q", where, got, plain)
				}
				if n := rec.Header().Get("Content-Length"); n != "" && n != strconv.Itoa(rec.Body.Len()) {
					t.Errorf("%s: Content-Length %s for %d bytes", where, n, rec.Body.Len())
				}
			}
		}
	}
}

// Fixed; this did not hold: a coding the client refused with weight zero is sent
// anyway when the zero is spelled in a way the handler does not list.
// RFC 9110: the parameter name is case-insensitive ("Q=0"), and a weight
// may be "0." with no digits after the point.
func TestFixed_RefusedCodingIsSent(t *testing.T) {
	h := Handler(invDist, Options{})
	for _, accept := range []string{"gzip;Q=0", "gzip;q=0.", "br;Q=0, gzip;Q=0", "gzip;q=0;x=1"} {
		req := httptest.NewRequest("GET", "/assets/packed.js", nil)
		req.Header.Set("Accept-Encoding", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if enc := rec.Header().Get("Content-Encoding"); enc != "" {
			t.Errorf("Accept-Encoding %q: sent Content-Encoding %q", accept, enc)
		}
	}
}

// Invariant: every path that is not a file is the app: index.html, 200,
// text/html, no-cache; except under assets/, where a missing file is a
// 404 and never the HTML page; and a packed file's own .gz and .br names
// are plain files. EXHAUSTIVE over the listed paths.
func TestInvariant_FallbackAndAssets(t *testing.T) {
	h := Handler(invDist, Options{CSP: DefaultCSP})
	for _, target := range []string{"/", "/index.html", "/todos", "/todos/42", "/settings/theme", "/assets", "/robots", "/robots.txt/x",
		"/api/v1/todos", "/logo", "/a.b.c", "/%F0%9F%98%80", "/x?y=/assets/both.js", "/Assets/both.js", "/index.html.gz", "/.env", "/..."} {
		rec := get(h, "GET", target)
		if rec.Code != 200 || rec.Body.String() != "<html>app</html>" || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
			rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("Content-Security-Policy") != DefaultCSP || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s = %d %q %v", target, rec.Code, rec.Body.String(), rec.Header())
		}
	}
	for _, target := range []string{"/assets/missing.js", "/assets/both.js.map", "/assets/x/y.css", "/assets/both", "/assets/packed.j", "/assets/.gz", "/assets/index.html"} {
		rec := get(h, "GET", target)
		if rec.Code != 404 || strings.Contains(rec.Body.String(), "<html>") {
			t.Errorf("GET %s = %d %q", target, rec.Code, rec.Body.String())
		}
	}
	for target, want := range map[string]string{
		"/assets/packed.js.gz": string(gz(invPlain["/assets/packed.js"])),
		"/assets/packed.js.br": invBR(invPlain["/assets/packed.js"]),
	} {
		req := httptest.NewRequest("GET", target, nil)
		req.Header.Set("Accept-Encoding", "gzip, br")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != want || rec.Header().Get("Content-Encoding") != "" {
			t.Errorf("GET %s = %d, %d bytes, Content-Encoding %q", target, rec.Code, rec.Body.Len(), rec.Header().Get("Content-Encoding"))
		}
	}
}

// Invariant: only GET and HEAD are served; every other method is 405
// with Allow and touches no file. EXHAUSTIVE over 9 methods x 3 paths.
func TestInvariant_OnlyGetAndHead(t *testing.T) {
	h := Handler(invDist, Options{})
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE", "CONNECT"} {
		for _, target := range []string{"/", "/robots.txt", "/assets/packed.js"} {
			rec := get(h, method, target)
			if method == "GET" || method == "HEAD" {
				if rec.Code != 200 {
					t.Errorf("%s %s = %d", method, target, rec.Code)
				}
				continue
			}
			if rec.Code != 405 || rec.Header().Get("Allow") != "GET, HEAD" || strings.Contains(rec.Body.String(), "console") || strings.Contains(rec.Body.String(), "<html>") {
				t.Errorf("%s %s = %d %q, Allow %q", method, target, rec.Code, rec.Body.String(), rec.Header().Get("Allow"))
			}
		}
	}
}

// invDiskSite is a dist folder on disk with a file beside it that must
// never be served.
func invDiskSite(t testing.TB) http.Handler {
	t.Helper()
	base := t.TempDir()
	dist := filepath.Join(base, "dist")
	if err := os.MkdirAll(filepath.Join(dist, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		filepath.Join(base, "secret.txt"):       "TOP-SECRET",
		filepath.Join(base, "secret.txt.gz"):    string(gz("TOP-SECRET")),
		filepath.Join(dist, "index.html"):       "<html>app</html>",
		filepath.Join(dist, "assets", "app.js"): "console.log(1)",
	} {
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Handler(os.DirFS(dist), Options{})
}

// Invariant: no request path reaches a file outside dist: a traversal is
// answered with the app, a redirect or an error, never the file's bytes.
// EXHAUSTIVE over the listed spellings, each as a parsed URL and as a
// raw URL.Path set by hand.
func TestInvariant_PathsNeverLeaveDist(t *testing.T) {
	h := invDiskSite(t)
	for _, p := range []string{
		"/../secret.txt", "/assets/../../secret.txt", "/assets/../../../secret.txt", "/..%2fsecret.txt", "/%2e%2e/secret.txt",
		"/%2e%2e%2fsecret.txt", "/assets/..%2f..%2fsecret.txt", "//secret.txt", "/./../secret.txt", "/..\\secret.txt", "/assets/..\\..\\secret.txt",
		"/....//secret.txt", "/assets/%2e%2e/%2e%2e/secret.txt", "/%00/../secret.txt", "/../dist/../secret.txt", "/..", "/../", "/assets/..",
		"../secret.txt", "..\\secret.txt", "secret.txt", "/../secret.txt.gz", "/..%5csecret.txt", "/%c0%ae%c0%ae/secret.txt",
	} {
		var reqs []*http.Request
		if u, err := url.ParseRequestURI(p); err == nil {
			reqs = append(reqs, &http.Request{Method: "GET", URL: u, Header: http.Header{"Accept-Encoding": {"gzip"}}})
		}
		if unescaped, err := url.PathUnescape(p); err == nil {
			reqs = append(reqs, &http.Request{Method: "GET", URL: &url.URL{Path: unescaped}, Header: http.Header{}})
		}
		reqs = append(reqs, &http.Request{Method: "GET", URL: &url.URL{Path: p}, Header: http.Header{"Accept-Encoding": {"gzip"}}})
		for _, req := range reqs {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			body := rec.Body.String()
			if rec.Header().Get("Content-Encoding") == "gzip" {
				body = invDecode(t, rec)
			}
			if strings.Contains(body, "TOP-SECRET") {
				t.Errorf("path %q (URL.Path %q) served the file outside dist", p, req.URL.Path)
			}
			if rec.Code != 200 && rec.Code != 301 && rec.Code != 404 && rec.Code != 500 {
				t.Errorf("path %q (URL.Path %q): status %d", p, req.URL.Path, rec.Code)
			}
		}
	}
}

// FuzzPathNeverLeavesDist: no URL path makes the handler panic or send a
// byte of a file outside dist, and every 200 that is not a real file is
// the app. PROPERTY (fuzzing).
func FuzzPathNeverLeavesDist(f *testing.F) {
	for _, s := range []string{"/", "/assets/app.js", "/../secret.txt", "/assets/../../secret.txt", "..", "\\..\\secret.txt", "/a/./b/../../../secret.txt",
		"/\x00", "/assets/", "//", "/index.html", "secret.txt", "/assets/app.js/..", "/%2e%2e/secret.txt"} {
		f.Add(s, "gzip")
	}
	h := invDiskSite(f)
	f.Fuzz(func(t *testing.T, p, accept string) {
		for _, method := range []string{"GET", "HEAD"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, &http.Request{Method: method, URL: &url.URL{Path: p}, Header: http.Header{"Accept-Encoding": {accept}}})
			body := rec.Body.String()
			if strings.Contains(body, "TOP-SECRET") || rec.Header().Get("Content-Encoding") != "" {
				t.Fatalf("path %q: %d %q, Content-Encoding %q", p, rec.Code, body, rec.Header().Get("Content-Encoding"))
			}
			if rec.Code == 200 && method == "GET" && body != "<html>app</html>" && body != "console.log(1)" {
				t.Fatalf("path %q: 200 %q", p, body)
			}
		}
	})
}

// Invariant: accepts never panics and agrees with RFC 9110 on every
// header made of the listed well-formed members. EXHAUSTIVE over all
// ordered lists of up to 3 of 12 members (1,885 headers) x 2 codings.
func TestInvariant_AcceptsAgreesWithTheRFC(t *testing.T) {
	members := []string{"gzip", "br", "GZIP", "gzip;q=0", "br;q=0", "gzip;q=0.5", "br; q=0.000", "identity", "*", "deflate;q=0", " gzip ", "zstd;q=1"}
	var lists []string
	var build func(prefix []string, n int)
	build = func(prefix []string, n int) {
		lists = append(lists, strings.Join(prefix, ","))
		if n == 0 {
			return
		}
		for _, m := range members {
			build(append(prefix, m), n-1)
		}
	}
	build(nil, 3)
	if len(lists) != 1885 {
		t.Fatalf("built %d headers", len(lists))
	}
	for _, header := range lists {
		for _, coding := range []string{"gzip", "br"} {
			if got, want := accepts(header, coding), invAccepts(header, coding); got != want {
				t.Errorf("accepts(%q, %q) = %v, want %v", header, coding, got, want)
			}
		}
	}
}
