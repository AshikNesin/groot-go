package jobs

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/config"
	"github.com/ashiknesin/groot-go/groot/core/schema"
	"github.com/ashiknesin/groot-go/groot/core/sqlitedb"
)

// The benchmarks run the queue over a real SQLite file holding a backlog
// of 100,000 due jobs: `go test ./groot/jobs -bench . -benchmem`.

func benchQueue(b *testing.B, backlog int) (*Queue, *sql.DB) {
	b.Helper()
	db, err := sqlitedb.Open(filepath.Join(b.TempDir(), "jobs.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err := schema.Migrate(db); err != nil {
		b.Fatal(err)
	}
	// Ten priorities and three names, created one millisecond apart.
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO jobs (id, name, state, priority, run_at, created_at)
		SELECT printf('job-%08d', i), 'name-' || (i % 3), 'created', i % 10, ? + i, ? + i FROM n`,
		backlog, t0.UnixMilli()-int64(backlog)-1, t0.UnixMilli()-int64(backlog)-1); err != nil {
		b.Fatal(err)
	}
	cfg := config.Default(config.Env{Mode: "test"})
	q := New(Options{DB: db, Config: &cfg, Now: func() time.Time { return t0 }, Logger: slog.New(slog.DiscardHandler)})
	return q, db
}

// BenchmarkClaim claims 10 jobs of one name from the backlog, then puts
// them back, so every iteration sees the same queue.
func BenchmarkClaim(b *testing.B) {
	q, db := benchQueue(b, 100_000)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		claimed, err := q.claim(ctx, []string{"name-1"}, 10, t0)
		if err != nil || len(claimed) != 10 {
			b.Fatalf("claimed %d: %v", len(claimed), err)
		}
		b.StopTimer()
		if _, err := db.Exec(`UPDATE jobs SET state = 'created', started_at = NULL WHERE state = 'active'`); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkClaimRareName claims the 10 jobs of a name that is rare in the
// backlog: the other 100,000 due jobs belong to names this worker does
// not handle.
func BenchmarkClaimRareName(b *testing.B) {
	q, db := benchQueue(b, 100_000)
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10)
		INSERT INTO jobs (id, name, state, priority, run_at, created_at)
		SELECT printf('rare-%02d', i), 'rare', 'created', i % 10, ? + i, ? + i FROM n`,
		t0.UnixMilli()-100, t0.UnixMilli()-100); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		claimed, err := q.claim(ctx, []string{"rare", "other"}, 10, t0)
		if err != nil || len(claimed) != 10 {
			b.Fatalf("claimed %d: %v", len(claimed), err)
		}
		b.StopTimer()
		if _, err := db.Exec(`UPDATE jobs SET state = 'created', started_at = NULL WHERE state = 'active'`); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}
