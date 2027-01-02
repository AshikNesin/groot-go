// Package spa serves a built single-page app (Vite's dist/ folder, usually
// embedded with go:embed) for every path the route table does not claim:
// real files as they are, any other path index.html, so the browser's own
// routes (/todos, /settings/theme) survive a reload.
//
// A file may be stored compressed: app.js.gz (and optionally app.js.br)
// beside or in place of app.js. A browser that accepts the encoding gets
// those bytes as they are; any other client gets app.js, unpacked from the
// .gz when the plain file is not there. The build writes them (see
// precompress in web/vite.groot.ts), so the server compresses nothing at
// run time and the binary embeds the small files only.
package spa

import (
	"bytes"
	"compress/gzip"
	"html"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// Options configure Handler. The zero value works.
type Options struct {
	// Name is the app's name, shown on the "UI not built" page.
	Name string
	// NotBuiltHTML replaces the default page shown when dist has no
	// index.html (a `go build` without building the UI first).
	NotBuiltHTML string
	// CSP, when set, is sent as the Content-Security-Policy of every
	// response. DefaultCSP suits a Vite build of the groot UI kit.
	CSP string
}

// DefaultCSP lets the page load only its own files. Inline styles are
// allowed: the UI kit's components set positions with style attributes.
// It does not suit the groot jobs dashboard: console-feed bundles
// regenerator-runtime, which calls Function() at load and stops the app
// under this policy. groot itself sends no CSP; neither does the template.
const DefaultCSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'"

// Handler serves dist as a single-page app.
func Handler(dist fs.FS, o Options) http.Handler {
	index, indexErr := fs.ReadFile(dist, "index.html")
	notBuilt := o.NotBuiltHTML
	if notBuilt == "" {
		notBuilt = defaultNotBuilt(o.Name)
	}
	files := http.FileServerFS(dist)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if o.CSP != "" {
			w.Header().Set("Content-Security-Policy", o.CSP)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name != "" && name != "." && name != "index.html" {
			plain, packed := isFile(dist, name), isFile(dist, name+".gz")
			if plain || packed {
				if strings.HasPrefix(name, "assets/") {
					// Vite names every file under assets/ by its content
					// hash, so a cached copy can never be stale.
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				encoding := ""
				if packed {
					w.Header().Add("Vary", "Accept-Encoding")
					accept := r.Header.Get("Accept-Encoding")
					switch {
					case accepts(accept, "br") && isFile(dist, name+".br"):
						encoding = "br"
					case accepts(accept, "gzip"):
						encoding = "gzip"
					}
				}
				switch {
				case encoding == "br":
					serveStored(w, r, dist, name, name+".br", encoding)
				case encoding == "gzip":
					serveStored(w, r, dist, name, name+".gz", encoding)
				case plain:
					files.ServeHTTP(w, r)
				default:
					serveUnpacked(w, r, dist, name)
				}
				return
			}
			if strings.HasPrefix(name, "assets/") {
				// A tab still running an old build asks for a chunk that no
				// longer exists: 404, not the HTML page.
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if indexErr != nil {
			_, _ = w.Write([]byte(notBuilt))
			return
		}
		_, _ = w.Write(index)
	})
}

func isFile(dist fs.FS, name string) bool {
	st, err := fs.Stat(dist, name)
	return err == nil && !st.IsDir()
}

// accepts reports whether an Accept-Encoding header allows coding.
func accepts(header, coding string) bool {
	for header != "" {
		var part string
		part, header, _ = strings.Cut(header, ",")
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), coding) {
			continue
		}
		for params != "" {
			var param string
			param, params, _ = strings.Cut(params, ";")
			k, v, _ := strings.Cut(param, "=")
			if strings.EqualFold(strings.TrimSpace(k), "q") {
				// q=0 in any spelling refuses the coding; so does a
				// weight that is no number.
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				return err == nil && q > 0
			}
		}
		return true
	}
	return false
}

func contentType(name string) string {
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// serveStored sends the compressed file stored as name's encoding.
func serveStored(w http.ResponseWriter, r *http.Request, dist fs.FS, name, stored, encoding string) {
	f, err := dist.Open(stored)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	content, ok := f.(io.ReadSeeker)
	if !ok {
		data, err := io.ReadAll(f)
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		content = bytes.NewReader(data)
	}
	w.Header().Set("Content-Type", contentType(name))
	w.Header().Set("Content-Encoding", encoding)
	http.ServeContent(w, r, "", time.Time{}, content)
}

// serveUnpacked sends name from its .gz to a client that does not accept
// gzip (a script, an old proxy): rare, so it is unpacked per request.
func serveUnpacked(w http.ResponseWriter, r *http.Request, dist fs.FS, name string) {
	f, err := dist.Open(name + ".gz")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	defer zr.Close()
	w.Header().Set("Content-Type", contentType(name))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, zr)
}

func defaultNotBuilt(name string) string {
	if name == "" {
		name = "app"
	}
	n := html.EscapeString(name)
	return `<!doctype html><meta charset="utf-8"><title>` + n + `</title>
<body style="font:14px system-ui;margin:4rem auto;max-width:36rem;line-height:1.5">
<h1 style="font-size:18px">The UI is not built into this binary</h1>
<p>Run <code>make build</code> (it builds <code>web/</code>, then the Go binary), or
<code>make dev</code> for the live-reloading UI. The API works regardless.</p>`
}
