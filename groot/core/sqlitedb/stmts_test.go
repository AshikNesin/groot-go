package sqlitedb

import (
	"sync"
	"testing"
)

func TestStmtsRunsQueriesFromEveryConnection(t *testing.T) {
	db := open(t)
	if _, err := db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	var s Stmts
	ctx := t.Context()
	if _, err := s.Exec(ctx, db, `INSERT INTO notes (body) VALUES (?)`, "first"); err != nil {
		t.Fatal(err)
	}
	// More callers than the pool has connections: each connection prepares
	// the statement once and every caller gets its row.
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		wg.Go(func() {
			var body string
			if err := s.QueryRow(ctx, db, `SELECT body FROM notes WHERE id = ?`, 1).Scan(&body); err != nil || body != "first" {
				t.Errorf("body %q, err %v, want first", body, err)
			}
			if _, err := s.Exec(ctx, db, `INSERT INTO notes (body) VALUES (?)`, "more"); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	rows, err := s.Query(ctx, db, `SELECT COUNT(*) FROM notes`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	if !rows.Next() || rows.Scan(&n) != nil || n != 33 {
		t.Fatalf("%d notes, want 33", n)
	}
}

func TestStmtsReportsBadSQL(t *testing.T) {
	db := open(t)
	var s Stmts
	var n int
	if err := s.QueryRow(t.Context(), db, `SELECT nothing FROM nowhere`).Scan(&n); err == nil {
		t.Fatal("QueryRow: no error for a missing table")
	}
	if _, err := s.Query(t.Context(), db, `SELECT nothing FROM nowhere`); err == nil {
		t.Fatal("Query: no error for a missing table")
	}
	if _, err := s.Exec(t.Context(), db, `DELETE FROM nowhere`); err == nil {
		t.Fatal("Exec: no error for a missing table")
	}
}
