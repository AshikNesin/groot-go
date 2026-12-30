package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/config"
	"github.com/ashiknesin/groot-go/groot/core/storage"
)

// The benchmarks call the real handler over a real SQLite file, signed in,
// with 50 todos: `go test ./app -bench . -benchmem`.

func benchApp(b *testing.B) (*App, string) {
	b.Helper()
	db, err := OpenDB(filepath.Join(b.TempDir(), "app.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	env, cfg, err := config.Load(config.MapEnv(map[string]string{"APP_ENV": "test", "ORIGIN": "http://localhost:3000"}), Configure)
	if err != nil {
		b.Fatal(err)
	}
	cfg.Auth.PasswordIterations = 1000
	a, err := New(Options{
		DB: db, Env: env, Config: &cfg,
		Storage: storage.NewMemory(time.Now),
		Dist:    fstest.MapFS{"index.html": {Data: []byte("<html>ui</html>")}},
	})
	if err != nil {
		b.Fatal(err)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/auth/setup", strings.NewReader(`{"email":"a@b.co","password":"secret12"}`)))
	var res struct{ Data struct{ Token string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Data.Token == "" {
		b.Fatalf("setup: %d %s", rec.Code, rec.Body)
	}
	for i := range 50 {
		if _, err := a.Todos.Create(b.Context(), CreateTodoInput{Title: fmt.Sprintf("todo number %d for the benchmark", i)}); err != nil {
			b.Fatal(err)
		}
	}
	return a, res.Data.Token
}

func benchRequest(b *testing.B, method, path, body string, want int) {
	a, token := benchApp(b)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			var rd *strings.Reader
			req := httptest.NewRequest(method, path, nil)
			if body != "" {
				rd = strings.NewReader(body)
				req = httptest.NewRequest(method, path, rd)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			a.ServeHTTP(rec, req)
			if rec.Code != want {
				b.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
			}
		}
	})
}

func BenchmarkHealth(b *testing.B)    { benchRequest(b, "GET", "/health", "", http.StatusOK) }
func BenchmarkAuthMe(b *testing.B)    { benchRequest(b, "GET", "/api/v1/auth/me", "", http.StatusOK) }
func BenchmarkListTodos(b *testing.B) { benchRequest(b, "GET", "/api/v1/todos", "", http.StatusOK) }
func BenchmarkGetTodo(b *testing.B)   { benchRequest(b, "GET", "/api/v1/todos/1", "", http.StatusOK) }
func BenchmarkUpdateTodo(b *testing.B) {
	benchRequest(b, "PUT", "/api/v1/todos/1", `{"completed":true}`, http.StatusOK)
}
func BenchmarkCreateTodo(b *testing.B) {
	benchRequest(b, "POST", "/api/v1/todos", `{"title":"bench"}`, http.StatusCreated)
}
