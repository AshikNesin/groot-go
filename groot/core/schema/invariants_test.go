package schema

import (
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ashiknesin/groot-go/groot/core/sqlitedb"
)

// The schema's implicit invariants. Each is EXHAUSTIVE over what the
// package embeds or creates: every migration file, every table, every
// column.

func invOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sqlitedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// invFiles lists the embedded migration files, in name order.
func invFiles(t *testing.T) []string {
	t.Helper()
	entries, err := fs.ReadDir(files, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != "README.md" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// EXHAUSTIVE (every embedded file): nothing in migrations/ is skipped in
// silence. Every file but the README is named NNN-name.sql with its own
// number, so Migrate runs all of them, and name order is numeric order.
func TestInvariantEveryEmbeddedFileIsAMigration(t *testing.T) {
	pattern := regexp.MustCompile(`^(\d{3})-[a-z0-9-]+\.sql$`)
	last := 0
	names := invFiles(t)
	if len(names) < 4 {
		t.Fatalf("only %d migration files embedded: %v", len(names), names)
	}
	for _, name := range names {
		m := pattern.FindStringSubmatch(name)
		if m == nil {
			t.Errorf("%s is not NNN-name.sql: Migrate would skip it without a word", name)
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n <= last {
			t.Errorf("%s: number %d does not come after %d", name, n, last)
		}
		last = n
	}
	if names[0] != "001-core.sql" {
		t.Errorf("the first migration is %s, want 001-core.sql", names[0])
	}
}

// EXHAUSTIVE (every embedded file): Migrate applies each file once, in
// order, records it under its number and name, and a second run does
// nothing.
func TestInvariantMigrateRecordsEveryFileOnce(t *testing.T) {
	db := invOpen(t, filepath.Join(t.TempDir(), "s.db"))
	names := invFiles(t)
	ran, err := Migrate(db)
	if err != nil || strings.Join(ran, ",") != strings.Join(names, ",") {
		t.Fatalf("first run = %v (%v), want %v", ran, err, names)
	}
	var want []string
	for _, name := range names {
		n, _ := strconv.Atoi(name[:3])
		want = append(want, fmt.Sprintf("%d:%s", n, name))
	}
	recorded := func() string {
		var got string
		if err := db.QueryRow(`SELECT group_concat(migration_number || ':' || migration_name, ',') FROM (SELECT * FROM groot_migrations ORDER BY migration_number)`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := recorded(); got != strings.Join(want, ",") {
		t.Fatalf("recorded %s, want %s", got, strings.Join(want, ","))
	}
	var before, after string
	dump := `SELECT group_concat(type || ' ' || name || ' ' || COALESCE(sql, ''), char(10)) FROM (SELECT * FROM sqlite_master ORDER BY name)`
	if err := db.QueryRow(dump).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if ran, err := Migrate(db); err != nil || len(ran) != 0 {
			t.Fatalf("run %d = %v (%v), want nothing", i+2, ran, err)
		}
	}
	if err := db.QueryRow(dump).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after || recorded() != strings.Join(want, ",") {
		t.Fatal("re-running Migrate changed the schema or the record")
	}
	// The app's own table of migrations is a different table.
	var appTable int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'migrations'`).Scan(&appTable); err != nil {
		t.Fatal(err)
	}
	if appTable != 0 {
		t.Fatal("the kit's migrations wrote the app's migrations table")
	}
}

// EXHAUSTIVE (every column of every kit table): a column that holds a time
// (…_at, timestamp) is declared INTEGER, for Unix milliseconds. The one
// exception is the migrations record's own executed_at, which SQLite fills
// with CURRENT_TIMESTAMP text.
func TestInvariantEveryTimeColumnIsAnInteger(t *testing.T) {
	db := invOpen(t, filepath.Join(t.TempDir(), "s.db"))
	if _, err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT m.name, p.name, p.type FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' ORDER BY m.name, p.cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	timeColumns := 0
	tables := map[string]bool{}
	for rows.Next() {
		var table, column, typ string
		if err := rows.Scan(&table, &column, &typ); err != nil {
			t.Fatal(err)
		}
		tables[table] = true
		if !strings.HasSuffix(column, "_at") && column != "timestamp" {
			continue
		}
		if table == Table && column == "executed_at" {
			if typ != "TIMESTAMP" {
				t.Errorf("%s.%s is %s", table, column, typ)
			}
			continue
		}
		timeColumns++
		if typ != "INTEGER" {
			t.Errorf("%s.%s is %s, want INTEGER (Unix milliseconds)", table, column, typ)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"users", "kv", "passkeys", "api_keys", "oauth_clients", "oauth_grants", "jobs", "job_schedules", "job_logs", "groot_migrations"} {
		if !tables[table] {
			t.Errorf("table %s is missing", table)
		}
	}
	if timeColumns < 20 {
		t.Fatalf("only %d time columns found: the check is not looking at the schema", timeColumns)
	}
}

// The rule the job queue leans on lives in the schema: at most one created
// or active job per name + singleton key, and any number of finished ones.
func TestInvariantSingletonIndexIsInTheSchema(t *testing.T) {
	db := invOpen(t, filepath.Join(t.TempDir(), "s.db"))
	if _, err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	insert := func(id, state string, key any) error {
		_, err := db.Exec(`INSERT INTO jobs (id, name, state, run_at, created_at, singleton_key) VALUES (?, 'n', ?, 0, 0, ?)`, id, state, key)
		return err
	}
	for i, c := range []struct {
		state string
		key   any
		ok    bool
	}{
		{"created", "k", true},
		{"created", "k", false},
		{"active", "k", false},
		{"completed", "k", true},
		{"failed", "k", true},
		{"cancelled", "k", true},
		{"cancelled", "k", true},
		{"created", "other", true},
		{"created", nil, true}, // no key: no limit
		{"created", nil, true},
	} {
		if err := insert(fmt.Sprint("id", i), c.state, c.key); (err == nil) != c.ok {
			t.Errorf("row %d (%s, %v): err = %v, want ok=%v", i, c.state, c.key, err, c.ok)
		}
	}
}

// Several processes starting on one fresh database never apply a file
// twice or leave the schema half built: when they are done every file is
// recorded once and a further run finds nothing to do. (A process that
// loses the race may fail its start with "table … already exists" or
// SQLITE_BUSY; it is not made to wait. See the report.)
func TestInvariantConcurrentStartsApplyEachFileOnce(t *testing.T) {
	names := invFiles(t)
	for round := 0; round < 10; round++ {
		path := filepath.Join(t.TempDir(), "s.db")
		var wg sync.WaitGroup
		winners := make([]int, 4)
		for i := range winners {
			wg.Add(1)
			go func() {
				defer wg.Done()
				db, err := sqlitedb.Open(path) // its own pool, as another process has
				if err != nil {
					return
				}
				defer db.Close()
				ran, _ := Migrate(db)
				winners[i] = len(ran)
			}()
		}
		wg.Wait()
		applied := 0
		for _, n := range winners {
			applied += n
		}
		db := invOpen(t, path)
		ran, err := Migrate(db)
		if err != nil {
			t.Fatalf("round %d: the run after the race failed: %v", round, err)
		}
		applied += len(ran)
		var recorded, distinct int
		if err := db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT migration_number) FROM groot_migrations`).Scan(&recorded, &distinct); err != nil {
			t.Fatal(err)
		}
		if applied != len(names) || recorded != len(names) || distinct != len(names) {
			t.Fatalf("round %d: %d files applied in all, %d recorded (%d distinct), want %d each", round, applied, recorded, distinct, len(names))
		}
	}
}
