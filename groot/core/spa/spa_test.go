package spa

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

var built = fstest.MapFS{
	"index.html":        {Data: []byte("<html>app</html>")},
	"favicon.svg":       {Data: []byte("<svg/>")},
	"assets/app-ab1.js": {Data: []byte("console.log(1)")},
}

func get(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestHandlerServesFilesAndFallsBackToIndex(t *testing.T) {
	h := Handler(built, Options{CSP: DefaultCSP})
	cases := []struct {
		target, body, cache string
		status              int
	}{
		{"/", "<html>app</html>", "no-cache", 200},
		{"/todos/42", "<html>app</html>", "no-cache", 200},
		{"/favicon.svg", "<svg/>", "no-cache", 200},
		{"/assets/app-ab1.js", "console.log(1)", "public, max-age=31536000, immutable", 200},
	}
	for _, c := range cases {
		rec := get(h, http.MethodGet, c.target)
		if rec.Code != c.status || rec.Body.String() != c.body || rec.Header().Get("Cache-Control") != c.cache {
			t.Errorf("GET %s = %d %q cache %q, want %d %q cache %q",
				c.target, rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"), c.status, c.body, c.cache)
		}
		if rec.Header().Get("Content-Security-Policy") != DefaultCSP {
			t.Errorf("GET %s: CSP header missing", c.target)
		}
	}
}

func TestHandlerAnswersAStaleChunkWith404(t *testing.T) {
	rec := get(Handler(built, Options{}), http.MethodGet, "/assets/app-old.js")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
}

func TestHandlerRefusesWrites(t *testing.T) {
	rec := get(Handler(built, Options{}), http.MethodPost, "/")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d, want 405", rec.Code)
	}
}

func TestHandlerExplainsAMissingBuild(t *testing.T) {
	rec := get(Handler(fstest.MapFS{}, Options{Name: "<demo>"}), http.MethodGet, "/")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "The UI is not built") || !strings.Contains(body, "<title>&lt;demo&gt;</title>") {
		t.Fatalf("status %d body %q", rec.Code, body)
	}
}

func gz(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

// A build that stores app.js only compressed: .gz always, .br for the big files.
var packed = fstest.MapFS{
	"index.html":            {Data: []byte("<html>app</html>")},
	"assets/app-ab1.js.gz":  {Data: gz("console.log(1)")},
	"assets/app-ab1.js.br":  {Data: []byte("brotli bytes")},
	"assets/app-cd2.css":    {Data: []byte("a{}")},
	"assets/app-cd2.css.gz": {Data: gz("a{}")},
}

func TestHandlerSendsAStoredEncodingTheClientAccepts(t *testing.T) {
	h := Handler(packed, Options{})
	cases := []struct {
		target, accept, encoding, body, ctype string
	}{
		{"/assets/app-ab1.js", "gzip, deflate, br, zstd", "br", "brotli bytes", "text/javascript; charset=utf-8"},
		{"/assets/app-ab1.js", "gzip, deflate", "gzip", string(gz("console.log(1)")), "text/javascript; charset=utf-8"},
		{"/assets/app-ab1.js", "br;q=0, gzip;q=0.5", "gzip", string(gz("console.log(1)")), "text/javascript; charset=utf-8"},
		{"/assets/app-ab1.js", "", "", "console.log(1)", "text/javascript; charset=utf-8"},
		{"/assets/app-ab1.js", "gzip;q=0", "", "console.log(1)", "text/javascript; charset=utf-8"},
		{"/assets/app-cd2.css", "br", "", "a{}", "text/css; charset=utf-8"},
		{"/assets/app-cd2.css", "gzip", "gzip", string(gz("a{}")), "text/css; charset=utf-8"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.target, nil)
		req.Header.Set("Accept-Encoding", c.accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		hd := rec.Header()
		if rec.Code != 200 || hd.Get("Content-Encoding") != c.encoding || rec.Body.String() != c.body || hd.Get("Content-Type") != c.ctype {
			t.Errorf("GET %s accepting %q = %d encoding %q type %q body %q, want 200 encoding %q type %q body %q",
				c.target, c.accept, rec.Code, hd.Get("Content-Encoding"), hd.Get("Content-Type"), rec.Body.String(), c.encoding, c.ctype, c.body)
		}
		if hd.Get("Vary") != "Accept-Encoding" || hd.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("GET %s: Vary %q Cache-Control %q", c.target, hd.Get("Vary"), hd.Get("Cache-Control"))
		}
	}
}

func TestHandlerAnswersAMissingPackedChunkWith404(t *testing.T) {
	rec := get(Handler(packed, Options{}), http.MethodGet, "/assets/app-old.js")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
}
