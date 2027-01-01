package kv

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/schema"
	"github.com/ashiknesin/groot-go/groot/core/sqlitedb"
)

// The benchmarks run the store over a real SQLite file holding 100,000
// keys of other namespaces: `go test ./groot/core/kv -bench . -benchmem`.

func benchStore(b *testing.B) *Store {
	b.Helper()
	db, err := sqlitedb.Open(filepath.Join(b.TempDir(), "kv.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err := schema.Migrate(db); err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100000)
		INSERT INTO kv (key, value) SELECT 'other:' || (i % 100) || ':' || i, '1' FROM n`); err != nil {
		b.Fatal(err)
	}
	s := New(db, func() time.Time { return time.UnixMilli(1_700_000_000_000) })
	for _, k := range []string{"mine:a", "mine:b", "mine:c"} {
		if err := s.Set(b.Context(), k, 1, 0); err != nil {
			b.Fatal(err)
		}
	}
	return s
}

// BenchmarkList lists the 3 keys of one namespace.
func BenchmarkList(b *testing.B) {
	s := benchStore(b).Namespace("mine")
	b.ReportAllocs()
	for b.Loop() {
		entries, err := s.List(b.Context(), "")
		if err != nil || len(entries) != 3 {
			b.Fatalf("listed %d: %v", len(entries), err)
		}
	}
}

// BenchmarkClear clears a namespace that holds nothing.
func BenchmarkClear(b *testing.B) {
	s := benchStore(b).Namespace("none")
	b.ReportAllocs()
	for b.Loop() {
		if n, err := s.Clear(b.Context(), ""); err != nil || n != 0 {
			b.Fatalf("cleared %d: %v", n, err)
		}
	}
}
