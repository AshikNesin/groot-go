package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/ashiknesin/groot-go/groot/core/api"
	"github.com/ashiknesin/groot-go/groot/core/config"
	"github.com/ashiknesin/groot-go/groot/core/storage"
	"github.com/ashiknesin/groot-go/groot/jobs"
)

// The todo feature's implicit invariants. Each comment names the level:
// EXHAUSTIVE (the whole finite domain), PROPERTY (generated inputs:
// evidence, not proof) or a literal case. TestFixed_* tests are
// invariants that did not hold when they were written: each is the minimal
// input, and the code is fixed.

// invWire is a todo as the API sends it, times as the strings on the wire.
type invWire struct {
	ID          int64   `json:"id"`
	Title       string  `json:"title"`
	Completed   bool    `json:"completed"`
	CompletedAt *string `json:"completedAt"`
	CreatedAt   string  `json:"createdAt"`
	UpdatedAt   string  `json:"updatedAt"`
}

func invTodo(t *testing.T, raw json.RawMessage) invWire {
	t.Helper()
	var w invWire
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return w
}

func invStr(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

// EXHAUSTIVE (2 starting states × 6 bodies, each sent twice): PUT changes
// exactly the fields it names; completedAt is set exactly when completed
// is true; marking a done todo done again keeps its first stamp; reopening
// clears it; createdAt never moves; updatedAt is the time of the last PUT,
// even for an empty body; and sending the same body again changes nothing
// (PUT is idempotent).
func TestInvariantUpdateStateMachineExhaustive(t *testing.T) {
	h := newHarness(t)
	h.signUp()
	const created, doneAt, putAt = "2026-03-01T12:00:00.000Z", "2026-03-01T13:00:00.000Z", "2026-03-01T15:00:00.000Z"
	cases := []struct {
		startDone   bool
		body        string
		title       string
		completed   bool
		completedAt string
	}{
		{false, `{}`, "first", false, "null"},
		{false, `{"title":"second"}`, "second", false, "null"},
		{false, `{"completed":true}`, "first", true, putAt},
		{false, `{"completed":false}`, "first", false, "null"},
		{false, `{"title":"second","completed":true}`, "second", true, putAt},
		{false, `{"title":"second","completed":false}`, "second", false, "null"},
		{true, `{}`, "first", true, doneAt},
		{true, `{"title":"second"}`, "second", true, doneAt},
		{true, `{"completed":true}`, "first", true, doneAt},
		{true, `{"completed":false}`, "first", false, "null"},
		{true, `{"title":"second","completed":true}`, "second", true, doneAt},
		{true, `{"title":"second","completed":false}`, "second", false, "null"},
		// null is "not given", as an omitted field.
		{true, `{"title":null,"completed":null}`, "first", true, doneAt},
	}
	start := h.now
	for i, c := range cases {
		h.now = start
		_, e, raw := h.call("POST", "/api/v1/todos", `{"title":"first"}`)
		todo := invTodo(t, e.Data)
		if todo.ID != int64(i+1) {
			t.Fatalf("case %d: created id %d: %s", i, todo.ID, raw)
		}
		path := "/api/v1/todos/" + strconv.FormatInt(todo.ID, 10)
		if c.startDone {
			h.now = start.Add(time.Hour)
			h.call("PUT", path, `{"completed":true}`)
		}
		h.now = start.Add(3 * time.Hour)
		var first string
		for round := 1; round <= 2; round++ {
			status, e, raw := h.call("PUT", path, c.body)
			got := invTodo(t, e.Data)
			if status != 200 || got.Title != c.title || got.Completed != c.completed || invStr(got.CompletedAt) != c.completedAt ||
				got.CreatedAt != created || got.UpdatedAt != putAt || got.ID != todo.ID {
				t.Fatalf("case %d (done=%v) PUT %s, round %d = %d %s", i, c.startDone, c.body, round, status, raw)
			}
			if got.Completed != (got.CompletedAt != nil) {
				t.Fatalf("case %d: completed=%v but completedAt=%s", i, got.Completed, invStr(got.CompletedAt))
			}
			if round == 1 {
				first = string(e.Data)
			} else if string(e.Data) != first {
				t.Fatalf("case %d: the second PUT %s answered %s, the first %s", i, c.body, e.Data, first)
			}
		}
		// What PUT answered is what GET reads.
		if _, e, _ := h.call("GET", path, ""); string(e.Data) != first {
			t.Fatalf("case %d: GET = %s, PUT answered %s", i, e.Data, first)
		}
	}
}

// The list is newest first with ties broken by id, so its order is total
// and the same on every read; an update does not move a todo; and a
// deleted id is never given out again.
func TestInvariantListOrderIsTotalAndIDsAreNeverReused(t *testing.T) {
	h := newHarness(t)
	h.signUp()
	ids := func() string {
		_, e, _ := h.call("GET", "/api/v1/todos", "")
		var list []invWire
		json.Unmarshal(e.Data, &list)
		out := []string{}
		for _, todo := range list {
			out = append(out, strconv.FormatInt(todo.ID, 10))
		}
		return strings.Join(out, ",")
	}
	if _, e, _ := h.call("GET", "/api/v1/todos", ""); string(e.Data) != "[]" {
		t.Fatalf("empty list = %s, want []", e.Data)
	}
	for i := 0; i < 4; i++ { // 1..4 share a createdAt
		h.call("POST", "/api/v1/todos", `{"title":"same instant"}`)
	}
	h.now = h.now.Add(-time.Hour) // the clock goes back: 5 and 6 are older than 1..4
	h.call("POST", "/api/v1/todos", `{"title":"older"}`)
	h.call("POST", "/api/v1/todos", `{"title":"older"}`)
	h.now = h.now.Add(2 * time.Hour)
	h.call("POST", "/api/v1/todos", `{"title":"newest"}`)
	const want = "7,4,3,2,1,6,5"
	for i := 0; i < 3; i++ {
		if got := ids(); got != want {
			t.Fatalf("read %d: order %s, want %s", i, got, want)
		}
	}
	h.now = h.now.Add(time.Hour)
	h.call("PUT", "/api/v1/todos/5", `{"title":"edited","completed":true}`)
	if got := ids(); got != want {
		t.Fatalf("after an update: order %s, want %s", got, want)
	}
	// Delete the newest and an old one: their ids are gone for good.
	for _, id := range []string{"7", "2"} {
		if status, _, _ := h.call("DELETE", "/api/v1/todos/"+id, ""); status != 204 {
			t.Fatalf("DELETE %s = %d", id, status)
		}
	}
	_, e, _ := h.call("POST", "/api/v1/todos", `{"title":"after deletes"}`)
	if got := invTodo(t, e.Data).ID; got != 8 {
		t.Fatalf("the next id is %d, want 8 (7 was deleted, not freed)", got)
	}
	if got := ids(); got != "8,4,3,1,6,5" {
		t.Fatalf("final order %s", got)
	}
	if status, e, _ := h.call("GET", "/api/v1/todos/7", ""); status != 404 || e.Error.Message != "Todo not found" {
		t.Fatalf("GET a deleted id = %d %+v", status, e.Error)
	}
}

// Validation errors have groot's {field: [messages]} shape, and a refused
// request writes nothing: no todo, no change to an existing one.
func TestInvariantValidationShapeAndNoWrite(t *testing.T) {
	h := newHarness(t)
	h.signUp()
	h.call("POST", "/api/v1/todos", `{"title":"keep"}`)
	_, e, _ := h.call("GET", "/api/v1/todos", "")
	before := string(e.Data)
	h.now = h.now.Add(time.Hour)
	cases := []struct {
		method, path, body string
		message            string
		details            map[string][]string
	}{
		{"POST", "/api/v1/todos", `{}`, "Validation failed", map[string][]string{"title": {"Title is required"}}},
		{"POST", "/api/v1/todos", ``, "Validation failed", map[string][]string{"title": {"Title is required"}}},
		{"POST", "/api/v1/todos", `{"title":""}`, "Validation failed", map[string][]string{"title": {"Title is required"}}},
		{"POST", "/api/v1/todos", `{"title":null}`, "Validation failed", map[string][]string{"title": {"Title is required"}}},
		{"POST", "/api/v1/todos", `{"title":123}`, "Validation failed", map[string][]string{"title": {"Invalid input: expected string, received number"}}},
		{"POST", "/api/v1/todos", `{"title":"x","completed":"yes"}`, "Validation failed", map[string][]string{"completed": {"Invalid input: expected boolean, received string"}}},
		{"POST", "/api/v1/todos", `{"title":`, "Invalid JSON body", nil},
		{"POST", "/api/v1/todos", `[]`, "Invalid JSON body", nil},
		{"PUT", "/api/v1/todos/1", `{"title":""}`, "Validation failed", map[string][]string{"title": {"Title is required"}}},
		{"PUT", "/api/v1/todos/1", `{"title":"","completed":true}`, "Validation failed", map[string][]string{"title": {"Title is required"}}},
		{"PUT", "/api/v1/todos/1", `{"completed":1}`, "Validation failed", map[string][]string{"completed": {"Invalid input: expected boolean, received number"}}},
		{"PUT", "/api/v1/todos/1", `{"title":["a"]}`, "Validation failed", map[string][]string{"title": {"Invalid input: expected string, received array"}}},
		{"PUT", "/api/v1/todos/1", `nope`, "Invalid JSON body", nil},
	}
	for _, c := range cases {
		status, e, raw := h.call(c.method, c.path, c.body)
		if status != 400 || e.Success || e.Error.Code != "VALIDATION_ERROR" || e.Error.Message != c.message || !reflect.DeepEqual(e.Error.Details, c.details) {
			t.Errorf("%s %s %s = %d %s", c.method, c.path, c.body, status, raw)
		}
	}
	if _, e, _ := h.call("GET", "/api/v1/todos", ""); string(e.Data) != before {
		t.Fatalf("refused requests changed the todos:\n%s\n→\n%s", before, e.Data)
	}
}

// EXHAUSTIVE over the id forms worth telling apart: an id is one or more
// ASCII digits naming a positive int64. Anything else is 400 "Invalid id
// format" for GET, PUT and DELETE alike, never a 404 or a 500.
func TestInvariantIDFormat(t *testing.T) {
	h := newHarness(t)
	h.signUp()
	h.call("POST", "/api/v1/todos", `{"title":"one"}`)
	for id, want := range map[string]int{
		"1":                    200,
		"01":                   200, // leading zeros still name 1
		"0000000000000000001":  200,
		"2":                    404,
		"9223372036854775807":  404, // the largest id
		"9223372036854775808":  400, // past int64
		"99999999999999999999": 400,
		"0":                    400,
		"-1":                   400,
		"+1":                   400,
		"1.0":                  400,
		"1e0":                  400,
		"0x1":                  400,
		"1 ":                   400,
		" 1":                   400,
		"abc":                  400,
		"١":                    400, // an Arabic-Indic one
		"１":                    400, // a full-width one
		"1,":                   400,
		"1_0":                  400,
	} {
		path := "/api/v1/todos/" + url.PathEscape(id)
		for _, method := range []string{"GET", "PUT"} {
			status, e, raw := h.call(method, path, `{}`)
			if status != want || (want == 400 && e.Error.Message != "Invalid id format") || (want == 404 && e.Error.Message != "Todo not found") {
				t.Errorf("%s %q = %d %s, want %d", method, id, status, raw, want)
			}
		}
	}
	if status, e, _ := h.call("DELETE", "/api/v1/todos/abc", ""); status != 400 || e.Error.Message != "Invalid id format" {
		t.Errorf("DELETE abc = %d %+v", status, e.Error)
	}
}

// Times are integer Unix milliseconds in the table and JavaScript ISO
// strings with milliseconds on the wire; sub-millisecond clock digits are
// dropped.
func TestInvariantTimestampsAreMillisInDBAndISOOnWire(t *testing.T) {
	h := newHarness(t)
	h.signUp()
	h.now = time.Date(2026, 3, 1, 12, 0, 0, 1_999_999, time.FixedZone("plus5", 5*3600)) // 07:00:00.001999999Z
	_, e, raw := h.call("POST", "/api/v1/todos", `{"title":"t","completed":true}`)
	want := `{"id":1,"title":"t","completed":true,"completedAt":"2026-03-01T07:00:00.001Z","createdAt":"2026-03-01T07:00:00.001Z","updatedAt":"2026-03-01T07:00:00.001Z"}`
	if string(e.Data) != want {
		t.Fatalf("create = %s", raw)
	}
	var row string
	err := h.app.Todos.DB.QueryRow(`SELECT typeof(created_at) || typeof(updated_at) || typeof(completed_at) || ':' || created_at || ',' || updated_at || ',' || completed_at FROM todos`).Scan(&row)
	if err != nil || row != "integerintegerinteger:1772348400001,1772348400001,1772348400001" {
		t.Fatalf("row = %q %v", row, err)
	}
	// Year boundaries and the epoch's far side format the same way.
	for ms, iso := range map[int64]string{
		0:               "1970-01-01T00:00:00.000Z",
		-1:              "1969-12-31T23:59:59.999Z",
		1798761599999:   "2026-12-31T23:59:59.999Z",
		253402300799999: "9999-12-31T23:59:59.999Z",
	} {
		b, _ := json.Marshal(api.MillisTime(ms))
		if string(b) != `"`+iso+`"` {
			t.Errorf("MillisTime(%d) = %s, want %s", ms, b, iso)
		}
	}
}

// No todo has an empty title, whichever door it comes through: the HTTP
// routes and the MCP tool all refuse one.
func TestInvariantNoEmptyTitleThroughAnyDoor(t *testing.T) {
	h := newHarness(t)
	h.signUp()
	h.call("POST", "/api/v1/todos", `{"title":"kept"}`)
	h.call("POST", "/api/v1/todos", `{"title":""}`)
	h.call("PUT", "/api/v1/todos/1", `{"title":""}`)
	_, e, _ := h.call("POST", "/api/v1/mcp/keys", `{"name":"test"}`)
	var key struct {
		Secret string `json:"secret"`
	}
	json.Unmarshal(e.Data, &key)
	req, _ := http.NewRequest("POST", h.srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_todo","arguments":{"title":""}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+key.Secret)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(reply), `"isError":true`) {
		t.Fatalf("create_todo with an empty title = %d %s, want a tool error", res.StatusCode, reply)
	}
	var empty, total int
	if err := h.app.Todos.DB.QueryRow(`SELECT COALESCE(SUM(title = ''), 0), COUNT(*) FROM todos`).Scan(&empty, &total); err != nil {
		t.Fatal(err)
	}
	if empty != 0 || total != 1 {
		t.Fatalf("%d todos, %d with an empty title; want 1 and 0", total, empty)
	}
}

// todo-cleanup deletes exactly the todos completed before the cutoff: one
// completed exactly daysToKeep days ago stays, a millisecond older goes,
// and an open todo is never deleted however old.
func TestInvariantCleanupBoundary(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	start := h.now
	h.now = start.Add(-time.Millisecond)
	older, _ := h.app.Todos.Create(ctx, CreateTodoInput{Title: "a millisecond older", Completed: true})
	ancient, _ := h.app.Todos.Create(ctx, CreateTodoInput{Title: "open and ancient"})
	h.now = start
	exact, _ := h.app.Todos.Create(ctx, CreateTodoInput{Title: "exactly at the cutoff", Completed: true})
	h.now = start.Add(10 * 24 * time.Hour)
	id, err := h.app.Jobs.Add(ctx, JobTodoCleanup, map[string]int{"daysToKeep": 10}, jobs.SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Jobs.Tick(ctx, jobs.TickOptions{}); err != nil {
		t.Fatal(err)
	}
	h.app.Jobs.Idle()
	job, _ := h.app.Jobs.Get(ctx, id)
	if job.State != jobs.StateCompleted || string(job.Output) != `{"daysToKeep":10,"deleted":1}` {
		t.Fatalf("job = %s %s", job.State, job.Output)
	}
	if _, err := h.app.Todos.FindByID(ctx, older.ID); err == nil {
		t.Error("the todo completed before the cutoff survived")
	}
	for _, keep := range []Todo{ancient, exact} {
		if _, err := h.app.Todos.FindByID(ctx, keep.ID); err != nil {
			t.Errorf("%q was deleted: %v", keep.Title, err)
		}
	}
}

// Fixed; this did not hold: todo-cleanup never deletes a todo completed less than
// daysToKeep days ago. Past 106,751 days the cutoff's
// time.Duration(days) * 24 * time.Hour overflows int64 and turns negative,
// the cutoff lands in the future, and a job asked to keep 200,000 days
// deletes every completed todo, including one completed this instant.
// Reachable from POST /api/v1/jobs {"jobName":"todo-cleanup","data":{"daysToKeep":200000}}.
func TestFixed_CleanupDaysToKeepOverflowDeletesEverything(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	fresh, _ := h.app.Todos.Create(ctx, CreateTodoInput{Title: "completed just now", Completed: true})
	id, err := h.app.Jobs.Add(ctx, JobTodoCleanup, map[string]int{"daysToKeep": 200000}, jobs.SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Jobs.Tick(ctx, jobs.TickOptions{}); err != nil {
		t.Fatal(err)
	}
	h.app.Jobs.Idle()
	job, _ := h.app.Jobs.Get(ctx, id)
	if _, err := h.app.Todos.FindByID(ctx, fresh.ID); err != nil {
		t.Fatalf("a todo completed this instant was deleted by a cleanup keeping 200000 days (job %s, output %s): %v", job.State, job.Output, err)
	}
}

// No service call holds a connection while asking for another: 64
// goroutines run every method against the pool of 8 and all finish, and
// every create got its own id.
func TestInvariantNoPoolDeadlockUnder64Goroutines(t *testing.T) {
	h := newHarness(t)
	todos := h.app.Todos
	ctx := context.Background()
	type result struct {
		ids []int64
		err error
	}
	done := make(chan result, 64)
	for g := 0; g < 64; g++ {
		go func() {
			var r result
			for i := 0; i < 5 && r.err == nil; i++ {
				title := fmt.Sprintf("g%d-%d", g, i)
				created, err := todos.Create(ctx, CreateTodoInput{Title: title})
				if err != nil {
					r.err = err
					break
				}
				r.ids = append(r.ids, created.ID)
				yes := true
				calls := []func() error{
					func() error { _, err := todos.FindAll(ctx); return err },
					func() error {
						got, err := todos.FindByID(ctx, created.ID)
						if err == nil && got.Title != title {
							err = fmt.Errorf("todo %d is %q, want %q", created.ID, got.Title, title)
						}
						return err
					},
					func() error {
						got, err := todos.Update(ctx, created.ID, UpdateTodoInput{Completed: &yes})
						if err == nil && (got.Title != title || !got.Completed || got.CompletedAt == nil) {
							err = fmt.Errorf("update of %d answered %+v", created.ID, got)
						}
						return err
					},
					func() error {
						if i%2 == 0 {
							return todos.Delete(ctx, created.ID)
						}
						return nil
					},
				}
				for _, call := range calls {
					if err := call(); err != nil {
						r.err = err
						break
					}
				}
			}
			done <- r
		}()
	}
	seen := map[int64]bool{}
	timeout := time.After(60 * time.Second)
	for g := 0; g < 64; g++ {
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatal(r.err)
			}
			for _, id := range r.ids {
				if seen[id] {
					t.Fatalf("id %d was given out twice", id)
				}
				seen[id] = true
			}
		case <-timeout:
			t.Fatalf("hung: %d of 64 goroutines finished", g)
		}
	}
	all, err := todos.FindAll(ctx)
	if err != nil || len(all) != 64*2 || len(seen) != 64*5 {
		t.Fatalf("%d todos left (%v), %d ids given out; want 128 and 320", len(all), err, len(seen))
	}
}

// invApp builds the app over a fresh database, for the fuzz targets (the
// tests use newHarness).
func invApp(tb testing.TB) *App {
	tb.Helper()
	db, err := OpenDB(filepath.Join(tb.TempDir(), "app.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { db.Close() })
	env, cfg, err := config.Load(config.MapEnv(map[string]string{"APP_ENV": "test", "ORIGIN": "http://localhost:3000"}), Configure)
	if err != nil {
		tb.Fatal(err)
	}
	cfg.Auth.PasswordIterations = 1000
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	a, err := New(Options{
		DB: db, Env: env, Config: &cfg,
		Storage: storage.NewMemory(func() time.Time { return now }),
		Dist:    fstest.MapFS{"index.html": {Data: []byte("<html>ui</html>")}},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		tb.Fatal(err)
	}
	return a
}

// PROPERTY (fuzz): any id segment answers 200, 400 or 404, never a 5xx;
// 200 or 404 only when the segment is ASCII digits naming a positive
// int64; and the answer for GET is the answer for PUT.
func FuzzTodoID(f *testing.F) {
	for _, seed := range []string{"1", "2", "0", "01", "-1", "+1", "1.0", "abc", "", " ", "9223372036854775807", "9223372036854775808",
		"١", "１", "1\x00", "\xff", "%", "%2F", "1/2", "..", ".", "1e3", "0x10", "1\n", "😀", "00000000000000000000000000000001"} {
		f.Add(seed)
	}
	a := invApp(f)
	setup := httptest.NewRecorder()
	a.ServeHTTP(setup, httptest.NewRequest("POST", "/api/v1/auth/setup", strings.NewReader(`{"email":"ada@example.com","password":"secret1"}`)))
	var s struct {
		Data struct{ Token string }
	}
	json.Unmarshal(setup.Body.Bytes(), &s)
	if s.Data.Token == "" {
		f.Fatalf("setup = %d %s", setup.Code, setup.Body)
	}
	if _, err := a.Todos.Create(context.Background(), CreateTodoInput{Title: "one"}); err != nil {
		f.Fatal(err)
	}
	call := func(method, segment string) int {
		req := httptest.NewRequest(method, "/api/v1/todos/x", strings.NewReader(`{}`))
		req.URL.Path = "/api/v1/todos/" + segment
		req.URL.RawPath = "/api/v1/todos/" + url.PathEscape(segment)
		req.Header.Set("Authorization", "Bearer "+s.Data.Token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		return rec.Code
	}
	f.Fuzz(func(t *testing.T, segment string) {
		if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, "/") || !utf8.ValidString(segment) {
			t.Skip("not one path segment")
		}
		get, put := call("GET", segment), call("PUT", segment)
		digits := true
		for _, c := range segment {
			digits = digits && c >= '0' && c <= '9'
		}
		id, err := strconv.ParseInt(segment, 10, 64)
		valid := digits && err == nil && id >= 1
		want := 400
		switch {
		case valid && id == 1:
			want = 200
		case valid:
			want = 404
		}
		if get != want || put != want {
			t.Fatalf("id %q: GET %d, PUT %d, want %d", segment, get, put, want)
		}
	})
}

// PROPERTY (fuzz): a title comes back exactly as it was stored, whatever
// characters it holds, from Create, FindByID, Update and FindAll; and the
// JSON the API would send for it decodes to the same title.
func FuzzTodoTitleRoundTrip(f *testing.F) {
	for _, seed := range []string{"milk", " ", "  padded  ", "a\x00b", "é", "😀", "line\nbreak", `"quoted"`, `back\slash`, "<script>", "%_", "'; DROP TABLE todos;--",
		"\u2028", "\ufeff", "a\tb", strings.Repeat("x", 5000), "\u0301", "NULL", "null", "0", "\r\n"} {
		f.Add(seed)
	}
	todos := invApp(f).Todos
	f.Fuzz(func(t *testing.T, title string) {
		if title == "" || !utf8.ValidString(title) {
			t.Skip("the API refuses an empty title and JSON cannot carry invalid UTF-8")
		}
		ctx := context.Background()
		created, err := todos.Create(ctx, CreateTodoInput{Title: title})
		if err != nil || created.Title != title {
			t.Fatalf("Create(%q) = %q %v", title, created.Title, err)
		}
		found, err := todos.FindByID(ctx, created.ID)
		if err != nil || found.Title != title {
			t.Fatalf("FindByID after Create(%q) = %q %v", title, found.Title, err)
		}
		done := true
		updated, err := todos.Update(ctx, created.ID, UpdateTodoInput{Completed: &done})
		if err != nil || updated.Title != title || !updated.Completed {
			t.Fatalf("Update kept %q as %q %v", title, updated.Title, err)
		}
		renamed, err := todos.Update(ctx, created.ID, UpdateTodoInput{Title: &title})
		if err != nil || renamed.Title != title {
			t.Fatalf("Update(title %q) = %q %v", title, renamed.Title, err)
		}
		all, err := todos.FindAll(ctx)
		if err != nil || len(all) != 1 || all[0].Title != title || all[0].ID != created.ID {
			t.Fatalf("FindAll after Create(%q) = %+v %v", title, all, err)
		}
		wire, err := json.Marshal(all[0])
		var back invWire
		if err != nil || json.Unmarshal(wire, &back) != nil || back.Title != title {
			t.Fatalf("the wire form of %q decodes to %q (%s)", title, back.Title, wire)
		}
		if err := todos.Delete(ctx, created.ID); err != nil {
			t.Fatal(err)
		}
	})
}
