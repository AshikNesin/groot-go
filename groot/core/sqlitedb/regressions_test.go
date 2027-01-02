package sqlitedb

import (
	"math/rand/v2"
	"sync"
	"testing"
)

// Fixed in d798163 (0.3.1): the pool kept two connections and reopened
// the rest, pragmas and all, on almost every busy request.
// The rule: whatever the load, the pool never holds more than MaxConns
// connections and never closes one to open it again. Checked after bursts
// of 1 to 256 concurrent readers and writers.
func TestPropPoolNeverReopensAConnection(t *testing.T) {
	db := open(t)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, n INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(0xd798163, 1))
	for burst := range 12 {
		clients := 1 + r.IntN(256)
		writes := r.IntN(2) == 0
		var wg sync.WaitGroup
		errs := make(chan error, clients)
		for c := range clients {
			wg.Go(func() {
				if writes && c%4 == 0 {
					_, err := db.ExecContext(t.Context(), `INSERT INTO t (n) VALUES (?)`, c)
					errs <- err
					return
				}
				var n int
				errs <- db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM t`).Scan(&n)
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("burst %d of %d clients: %v", burst, clients, err)
			}
		}
		s := db.Stats()
		if s.OpenConnections > MaxConns || s.InUse != 0 {
			t.Fatalf("burst %d of %d clients: %d connections open, %d in use; want at most %d and 0", burst, clients, s.OpenConnections, s.InUse, MaxConns)
		}
		if closed := s.MaxIdleClosed + s.MaxIdleTimeClosed + s.MaxLifetimeClosed; closed != 0 {
			t.Fatalf("burst %d of %d clients: the pool closed %d connections it will have to reopen", burst, clients, closed)
		}
	}
}
