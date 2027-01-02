package sqlitedb

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// The package's implicit invariants. Each comment names the level:
// EXHAUSTIVE (the whole finite domain), PROPERTY (generated inputs:
// evidence, not proof) or a literal case.

// EXHAUSTIVE (all 8 connections): every pooled connection carries every
// pragma, not only the first one opened. foreign_keys and busy_timeout are
// per connection in SQLite, so one without them would drop cascades or
// fail under a second writer on one request in eight.
func TestInvariantEveryConnectionHasThePragmas(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	var held []*sql.Conn
	for i := 0; i < MaxConns; i++ {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for i, c := range held {
		var fk, busy, sync int
		var mode string
		for pragma, dest := range map[string]any{"foreign_keys": &fk, "busy_timeout": &busy, "synchronous": &sync, "journal_mode": &mode} {
			if err := c.QueryRowContext(ctx, `PRAGMA `+pragma).Scan(dest); err != nil {
				t.Fatal(err)
			}
		}
		if fk != 1 || busy != 5000 || sync != 1 || mode != "wal" {
			t.Errorf("connection %d: foreign_keys=%d busy_timeout=%d synchronous=%d journal_mode=%s, want 1 5000 1 wal", i, fk, busy, sync, mode)
		}
		c.Close()
	}
}

// PROPERTY (seeded, 500 paths): DSN keeps the caller's path and parameters
// as its start, adds the pragmas exactly once at the end, and has exactly
// one more "?" than the path only when the path had none.
func TestInvariantDSNAppendsPragmasOnce(t *testing.T) {
	rng := rand.New(rand.NewPCG(8, 9))
	parts := []string{"app.db", "/var/lib/x.db", "file:x.db", ":memory:", "a b.db", "?", "&", "mode=ro", "_pragma=cache_size(100)", "cache=shared", "%3F", "", "=", "é"}
	for i := 0; i < 500; i++ {
		var b strings.Builder
		for n := 1 + rng.IntN(5); n > 0; n-- {
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		path := b.String()
		got := DSN(path)
		if !strings.HasPrefix(got, path) || !strings.HasSuffix(got, Pragmas) {
			t.Fatalf("DSN(%q) = %q", path, got)
		}
		if n := strings.Count(got, Pragmas); n != 1 {
			t.Fatalf("DSN(%q) holds the pragmas %d times", path, n)
		}
		glue := got[len(path) : len(got)-len(Pragmas)]
		want := "&"
		switch {
		case !strings.Contains(path, "?"):
			want = "?"
		case strings.HasSuffix(path, "?"), strings.HasSuffix(path, "&"):
			want = ""
		}
		if glue != want {
			t.Fatalf("DSN(%q) joins with %q, want %q", path, glue, want)
		}
	}
}

// invMigrations builds n migrations, each creating table tNNN.
func invMigrations(numbers ...int) fstest.MapFS {
	files := fstest.MapFS{"m/README.md": {Data: []byte("not a migration")}}
	for _, n := range numbers {
		files[fmt.Sprintf("m/%03d-t.sql", n)] = &fstest.MapFile{Data: []byte(fmt.Sprintf(`CREATE TABLE t%03d (id INTEGER PRIMARY KEY);`, n))}
	}
	return files
}

func invRecorded(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var got sql.NullString
	if err := db.QueryRow(`SELECT group_concat(migration_number || ':' || migration_name, ' ') FROM (SELECT * FROM ` + table + ` ORDER BY migration_number)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got.String
}

// EXHAUSTIVE (every way to deploy 5 migrations in two releases: all 32
// subsets first, then the full set): each file runs exactly once, a run
// applies its pending files in numeric order, and the end state is the
// same whatever the first release held.
func TestInvariantMigrateRunsEachFileOnceWhateverTheHistory(t *testing.T) {
	all := []int{1, 2, 3, 10, 100}
	for mask := 0; mask < 1<<len(all); mask++ {
		db := open(t)
		var first []int
		var wantFirst, wantSecond []string
		for i, n := range all {
			name := fmt.Sprintf("%03d-t.sql", n)
			if mask&(1<<i) != 0 {
				first = append(first, n)
				wantFirst = append(wantFirst, name)
			} else {
				wantSecond = append(wantSecond, name)
			}
		}
		ran, err := Migrate(db, Migrations{FS: invMigrations(first...), Dir: "m"})
		if err != nil || !reflect.DeepEqual(ran, wantFirst) {
			t.Fatalf("subset %05b: first release ran %v (%v), want %v", mask, ran, err, wantFirst)
		}
		full := Migrations{FS: invMigrations(all...), Dir: "m"}
		ran, err = Migrate(db, full)
		if err != nil || !reflect.DeepEqual(ran, wantSecond) {
			t.Fatalf("subset %05b: second release ran %v (%v), want %v", mask, ran, err, wantSecond)
		}
		if ran, err = Migrate(db, full); err != nil || ran != nil {
			t.Fatalf("subset %05b: a third run ran %v (%v)", mask, ran, err)
		}
		if got, want := invRecorded(t, db, "migrations"), "1:001-t.sql 2:002-t.sql 3:003-t.sql 10:010-t.sql 100:100-t.sql"; got != want {
			t.Fatalf("subset %05b: recorded %q, want %q", mask, got, want)
		}
		var tables int
		db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name GLOB 't[0-9][0-9][0-9]'`).Scan(&tables)
		if tables != 5 {
			t.Fatalf("subset %05b: %d tables, want 5", mask, tables)
		}
		db.Close()
	}
}

// A failing file stops the run: nothing of it stays, no later file runs,
// the earlier ones stay recorded, and the next start resumes from it.
func TestInvariantMigrateStopsAtTheFirstFailure(t *testing.T) {
	db := open(t)
	files := invMigrations(1, 3)
	files["m/002-bad.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE half (id INTEGER); INSERT INTO half VALUES (1); CREATE TABLE half (id INTEGER);`)}
	m := Migrations{FS: files, Dir: "m"}
	ran, err := Migrate(db, m)
	if err == nil || !reflect.DeepEqual(ran, []string{"001-t.sql"}) {
		t.Fatalf("ran %v, err %v; want [001-t.sql] and an error", ran, err)
	}
	if got := invRecorded(t, db, "migrations"); got != "1:001-t.sql" {
		t.Fatalf("recorded %q", got)
	}
	var leftovers int
	db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('half', 't003')`).Scan(&leftovers)
	if leftovers != 0 {
		t.Fatalf("%d tables of the failed or later files exist", leftovers)
	}
	files["m/002-bad.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE half (id INTEGER);`)}
	ran, err = Migrate(db, m)
	if err != nil || !reflect.DeepEqual(ran, []string{"002-bad.sql", "003-t.sql"}) {
		t.Fatalf("after the fix ran %v (%v)", ran, err)
	}
}

// The naming rule is silent: a file that is not exactly NNN-name.sql
// (three digits) is never run and never reported. A fourth digit, so the
// 1000th migration, falls outside it.
func TestInvariantMigrateIgnoresFilesOutsideThePattern(t *testing.T) {
	db := open(t)
	files := fstest.MapFS{}
	for _, name := range []string{"1000-big.sql", "01-short.sql", "001_underscore.sql", "001-upper.SQL", "001-.sql", "a001-x.sql", "001-x.sql.bak", "-01-x.sql"} {
		files["m/"+name] = &fstest.MapFile{Data: []byte(`CREATE TABLE should_not_exist_` + fmt.Sprint(len(files)) + ` (id INTEGER);`)}
	}
	files["m/999-last.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE last (id INTEGER);`)}
	ran, err := Migrate(db, Migrations{FS: files, Dir: "m"})
	if err != nil || !reflect.DeepEqual(ran, []string{"999-last.sql"}) {
		t.Fatalf("ran %v (%v), want only 999-last.sql", ran, err)
	}
	var tables int
	db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'should_not_exist%'`).Scan(&tables)
	if tables != 0 {
		t.Fatalf("%d ignored files ran", tables)
	}
}

// The prepared-statement cache never serves a stale plan: after the table
// a cached query reads changes shape, the same query text sees the new
// shape.
func TestInvariantStmtsSurviveSchemaChanges(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	var s Stmts
	columns := func() string {
		rows, err := s.Query(ctx, db, `SELECT * FROM notes ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s:%d", strings.Join(cols, ","), n)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.Exec(ctx, db, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`)
	exec(`INSERT INTO notes (body) VALUES (?)`, "a")
	// Warm the statement on every pooled connection.
	for i := 0; i < 2*MaxConns; i++ {
		if got := columns(); got != "id,body:1" {
			t.Fatalf("before = %s", got)
		}
	}
	exec(`ALTER TABLE notes ADD COLUMN done INTEGER NOT NULL DEFAULT 0`)
	for i := 0; i < 2*MaxConns; i++ {
		if got := columns(); got != "id,body,done:1" {
			t.Fatalf("after ADD COLUMN, call %d = %s", i, got)
		}
	}
	exec(`DROP TABLE notes`)
	if _, err := s.Query(ctx, db, `SELECT * FROM notes ORDER BY id`); err == nil {
		t.Fatal("the cached query still answers after DROP TABLE")
	}
	exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, title TEXT)`)
	exec(`INSERT INTO notes (title) VALUES (?)`, "b")
	exec(`INSERT INTO notes (title) VALUES (?)`, "c")
	for i := 0; i < 2*MaxConns; i++ {
		if got := columns(); got != "id,title:2" {
			t.Fatalf("after re-creating the table, call %d = %s", i, got)
		}
	}
}

// Under concurrency each query text gets its own statement and its own
// answer: 64 goroutines run 16 different queries through one Stmts and
// none sees another's result, a bad query keeps failing without poisoning
// the rest, and nothing hangs on the pool of 8.
func TestInvariantStmtsKeepQueriesApartUnderConcurrency(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	var s Stmts
	if _, err := db.Exec(`CREATE TABLE n (v INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 64)
	for g := 0; g < 64; g++ {
		go func() {
			for i := 0; i < 40; i++ {
				k := (g + i) % 16
				var got, arg int
				query := fmt.Sprintf(`SELECT %d, ?`, k)
				if err := s.QueryRow(ctx, db, query, g).Scan(&got, &arg); err != nil || got != k || arg != g {
					done <- fmt.Errorf("%s with %d = %d, %d (%v)", query, g, got, arg, err)
					return
				}
				if _, err := s.Exec(ctx, db, `INSERT INTO n (v) VALUES (?)`, g*1000+i); err != nil {
					done <- err
					return
				}
				rows, err := s.Query(ctx, db, `SELECT v FROM n WHERE v = ?`, g*1000+i)
				if err != nil {
					done <- err
					return
				}
				count := 0
				for rows.Next() {
					count++
				}
				rows.Close()
				if count != 1 {
					done <- fmt.Errorf("goroutine %d read %d rows of its own insert", g, count)
					return
				}
				if _, err := s.Exec(ctx, db, `DELETE FROM missing_table`); err == nil {
					done <- fmt.Errorf("bad SQL succeeded")
					return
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
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM n`).Scan(&n)
	if n != 64*40 {
		t.Fatalf("%d rows, want 2560", n)
	}
	if in := db.Stats().InUse; in != 0 {
		t.Fatalf("%d connections still in use", in)
	}
}

// The rule AGENTS.md states, shown to be real: holding rows open while
// querying the pool again deadlocks once 8 callers do it. Eight goroutines
// each hold a connection and ask for a second; none gets one until a
// timeout frees them.
func TestInvariantNestedQueriesExhaustThePool(t *testing.T) {
	db := open(t)
	if _, err := db.Exec(`CREATE TABLE n (v INTEGER); INSERT INTO n VALUES (1), (2)`); err != nil {
		t.Fatal(err)
	}
	var holding, tried, finished sync.WaitGroup
	release, closeRows := make(chan struct{}), make(chan struct{})
	failed := make([]bool, MaxConns)
	for g := 0; g < MaxConns; g++ {
		holding.Add(1)
		tried.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			rows, err := db.Query(`SELECT v FROM n`)
			if err != nil {
				t.Error(err)
				holding.Done()
				tried.Done()
				return
			}
			defer rows.Close()
			rows.Next()
			holding.Done()
			<-release
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			var v int
			failed[g] = db.QueryRowContext(ctx, `SELECT 1`).Scan(&v) != nil
			tried.Done()
			<-closeRows // keep the first connection until everyone has tried
		}()
	}
	holding.Wait()
	close(release)
	tried.Wait()
	close(closeRows)
	finished.Wait()
	for g, f := range failed {
		if !f {
			t.Fatalf("goroutine %d got a ninth connection", g)
		}
	}
}
