package kv

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/schema"
	"github.com/ashiknesin/groot-go/groot/core/sqlitedb"
)

// The store's implicit invariants. Each comment names the level:
// EXHAUSTIVE (the whole finite domain), PROPERTY (generated inputs:
// evidence, not proof) or a literal case.

const invStart = int64(1_700_000_000_000)

func invStore(tb testing.TB) (*Store, *atomic.Int64) {
	tb.Helper()
	db, err := sqlitedb.Open(filepath.Join(tb.TempDir(), "kv.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { db.Close() })
	if _, err := schema.Migrate(db); err != nil {
		tb.Fatal(err)
	}
	now := &atomic.Int64{}
	now.Store(invStart)
	return New(db, func() time.Time { return time.UnixMilli(now.Load()) }), now
}

// EXHAUSTIVE (7 readers × 3 instants): every operation agrees on when an
// entry stops being live: it is live one millisecond before its expiry
// and gone exactly at it, for Get, Has, Take, List, Add and PurgeExpired
// alike.
func TestInvariantExpiryBoundaryIsTheSameEverywhere(t *testing.T) {
	s, now := invStore(t)
	ctx := t.Context()
	type probe struct {
		name string
		live func(key string) bool // does this operation see key as live?
	}
	probes := []probe{
		{"Get", func(k string) bool { var v int; ok, _ := s.Get(ctx, k, &v); return ok && v == 7 }},
		{"Has", func(k string) bool { ok, _ := s.Has(ctx, k); return ok }},
		{"Take", func(k string) bool { var v int; ok, _ := s.Take(ctx, k, &v); return ok && v == 7 }},
		{"List", func(k string) bool {
			e, _ := s.List(ctx, k)
			return len(e) == 1 && e[0].Key == k && string(e[0].Value) == "7"
		}},
		{"Add", func(k string) bool { wrote, _ := s.Add(ctx, k, 8, time.Hour); return !wrote }},
		{"PurgeExpired", func(k string) bool { n, _ := s.PurgeExpired(ctx); return n == 0 }},
		{"Has after PurgeExpired", func(k string) bool {
			s.PurgeExpired(ctx)
			ok, _ := s.Has(ctx, k)
			return ok
		}},
	}
	for _, c := range []struct {
		afterMs int64
		live    bool
	}{{999, true}, {1000, false}, {1001, false}} {
		for i, p := range probes {
			key := fmt.Sprintf("k-%d-%d", c.afterMs, i)
			now.Store(invStart)
			if err := s.Set(ctx, key, 7, time.Second); err != nil {
				t.Fatal(err)
			}
			now.Store(invStart + c.afterMs)
			if got := p.live(key); got != c.live {
				t.Errorf("%s at +%dms: live = %v, want %v", p.name, c.afterMs, got, c.live)
			}
		}
	}
}

// A ttl of zero never expires, and Set over an expiring entry with ttl
// zero removes the expiry.
func TestInvariantZeroTTLNeverExpires(t *testing.T) {
	s, now := invStore(t)
	ctx := t.Context()
	s.Set(ctx, "forever", "a", 0)
	s.Set(ctx, "was-short", "a", time.Second)
	s.Set(ctx, "was-short", "b", 0)
	now.Store(invStart + 200*365*24*3600*1000) // two centuries
	for key, want := range map[string]string{"forever": "a", "was-short": "b"} {
		var v string
		if ok, err := s.Get(ctx, key, &v); !ok || err != nil || v != want {
			t.Errorf("%s = %q %v %v, want %q", key, v, ok, err, want)
		}
	}
	if n, _ := s.PurgeExpired(ctx); n != 0 {
		t.Errorf("purged %d entries that never expire", n)
	}
}

// Get after Set returns the value that was set, for every JSON shape, and
// the last Set wins.
func TestInvariantGetAfterSetRoundTrips(t *testing.T) {
	s, _ := invStore(t)
	ctx := t.Context()
	type doc struct {
		A string             `json:"a"`
		N int64              `json:"n"`
		F float64            `json:"f"`
		L []string           `json:"l"`
		M map[string]*string `json:"m"`
		B []byte             `json:"b"`
	}
	// want is what the row holds: the value's JSON.
	cases := []struct {
		value any
		want  string
	}{
		{"", `""`},
		{"line\nbreak \"q\" é", `"line\nbreak \"q\" é"`},
		{"a\x00b <tag> & 😀", `"a\u0000b \u003ctag\u003e \u0026 😀"`},
		{int64(-9223372036854775808), `-9223372036854775808`},
		{uint64(18446744073709551615), `18446744073709551615`},
		{0.1, `0.1`},
		{true, `true`},
		{false, `false`},
		{nil, `null`},
		{doc{A: "x", N: 9007199254740993, F: 1e-7, L: []string{}, M: map[string]*string{"k": nil}, B: []byte{0, 255}}, `{"a":"x","n":9007199254740993,"f":1e-7,"l":[],"m":{"k":null},"b":"AP8="}`},
	}
	for _, c := range cases {
		value, want := c.value, c.want
		if err := s.Set(ctx, "k", "overwritten", 0); err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, "k", value, time.Minute); err != nil {
			t.Fatalf("Set(%#v): %v", value, err)
		}
		var raw json.RawMessage
		if ok, err := s.Get(ctx, "k", &raw); !ok || err != nil || string(raw) != want {
			t.Errorf("Set(%#v) then Get = %s %v %v, want %s", value, raw, ok, err, want)
		}
	}
	// A typed read gets the same value back, 64-bit integers included.
	s.Set(ctx, "doc", doc{A: "x", N: 9007199254740993, B: []byte{0, 255}}, 0)
	var got doc
	if ok, err := s.Get(ctx, "doc", &got); !ok || err != nil || got.A != "x" || got.N != 9007199254740993 || string(got.B) != "\x00\xff" {
		t.Errorf("typed Get = %+v %v %v", got, ok, err)
	}
	// A value that is not JSON is refused and leaves the old value.
	if err := s.Set(ctx, "doc", func() {}, 0); err == nil {
		t.Error("Set(func) succeeded")
	}
	if ok, _ := s.Get(ctx, "doc", &got); !ok || got.A != "x" {
		t.Errorf("a refused Set changed the entry: %+v", got)
	}
}

// Keys are opaque bytes: the LIKE wildcards % and _, the escape character,
// case, and the namespace separator match only themselves in every
// operation.
func TestInvariantKeysAndPrefixesAreLiteral(t *testing.T) {
	s, _ := invStore(t)
	ctx := t.Context()
	keys := []string{"a%", "a_", "ab", "a", "A%", `a\`, "a:b", "%", "_", "", "a%c", "ab:c"}
	for i, k := range keys {
		if err := s.Set(ctx, k, i, 0); err != nil {
			t.Fatal(err)
		}
	}
	for i, k := range keys {
		var v int
		if ok, err := s.Get(ctx, k, &v); !ok || err != nil || v != i {
			t.Errorf("Get(%q) = %d %v %v, want %d", k, v, ok, err, i)
		}
	}
	for prefix, want := range map[string]string{
		"a%": "a%,a%c",
		"a_": "a_",
		"%":  "%",
		"_":  "_",
		`a\`: `a\`,
		"a":  `a,a%,a%c,a:b,a\,a_,ab,ab:c`,
		"A":  "A%",
		"ab": "ab,ab:c",
		"b":  "",
		"":   `,%,A%,_,a,a%,a%c,a:b,a\,a_,ab,ab:c`,
	} {
		entries, err := s.List(ctx, prefix)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, e := range entries {
			got = append(got, e.Key)
		}
		if strings.Join(got, ",") != want {
			t.Errorf("List(%q) = %q, want %q", prefix, strings.Join(got, ","), want)
		}
	}
	if n, err := s.Clear(ctx, "a%"); n != 2 || err != nil {
		t.Errorf("Clear(a%%) = %d %v, want 2", n, err)
	}
	if n, err := s.Clear(ctx, "_"); n != 1 || err != nil {
		t.Errorf("Clear(_) = %d %v, want 1", n, err)
	}
	if ok, _ := s.Delete(ctx, "%"); !ok {
		t.Error("Delete(%) found nothing")
	}
	left, _ := s.List(ctx, "")
	if len(left) != 8 {
		t.Errorf("%d entries left, want 8: %v", len(left), left)
	}
}

// A namespace sees and clears only its own keys: not a sibling whose name
// starts the same, not the root key with the namespace's name; nested
// namespaces compose.
func TestInvariantNamespacesAreIsolated(t *testing.T) {
	root, _ := invStore(t)
	ctx := t.Context()
	a, ab, nested := root.Namespace("a"), root.Namespace("ab"), root.Namespace("a").Namespace("b")
	root.Set(ctx, "a", "root-a", 0)
	root.Set(ctx, "a;x", "root-a;x", 0) // ';' sorts right after ':'
	a.Set(ctx, "x", "a-x", 0)
	a.Set(ctx, "", "a-empty", 0)
	ab.Set(ctx, "x", "ab-x", 0)
	nested.Set(ctx, "x", "a-b-x", 0)

	list := func(s *Store) string {
		entries, err := s.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, e := range entries {
			out = append(out, e.Key+"="+string(e.Value))
		}
		return strings.Join(out, " ")
	}
	if got, want := list(a), `="a-empty" b:x="a-b-x" x="a-x"`; got != want {
		t.Errorf("namespace a lists %s, want %s", got, want)
	}
	if got, want := list(nested), `x="a-b-x"`; got != want {
		t.Errorf("namespace a:b lists %s, want %s", got, want)
	}
	var v string
	if ok, _ := a.Get(ctx, "b:x", &v); !ok || v != "a-b-x" {
		t.Errorf("a.Get(b:x) = %q %v", v, ok)
	}
	if n, _ := a.Clear(ctx, ""); n != 3 {
		t.Errorf("a.Clear = %d, want 3", n)
	}
	if got, want := list(root), `a="root-a" a;x="root-a;x" ab:x="ab-x"`; got != want {
		t.Errorf("after a.Clear the table holds %s, want %s", got, want)
	}
}

// invModelEntry is the model's view of one row.
type invModelEntry struct {
	value   int
	expires int64 // 0: never
}

// PROPERTY (seeded, 3000 operations): the store behaves as a map with
// expiry. Every operation's answer matches a model kept in Go, over keys
// chosen to collide on prefixes, wildcards and namespaces, with the clock
// moving forwards and backwards.
func TestInvariantStoreMatchesAMapWithExpiry(t *testing.T) {
	root, now := invStore(t)
	ctx := t.Context()
	rng := rand.New(rand.NewPCG(7, 11))
	model := map[string]invModelEntry{} // by full key
	live := func(full string) bool {
		e, ok := model[full]
		return ok && (e.expires == 0 || e.expires > now.Load())
	}
	namespaces := []string{"", "n:", "n:m:", "nn:"}
	stores := []*Store{root, root.Namespace("n"), root.Namespace("n").Namespace("m"), root.Namespace("nn")}
	keys := []string{"", "a", "ab", "a%", "a_", "A", "m:a", "n:a", "%", "z"}
	ttls := []time.Duration{0, time.Millisecond, 50 * time.Millisecond, time.Second}
	for step := 0; step < 3000; step++ {
		which := rng.IntN(len(stores))
		s, ns := stores[which], namespaces[which]
		key := keys[rng.IntN(len(keys))]
		full := ns + key
		ttl := ttls[rng.IntN(len(ttls))]
		expires := int64(0)
		if ttl > 0 {
			expires = now.Load() + ttl.Milliseconds()
		}
		where := fmt.Sprintf("step %d ns %q key %q", step, ns, key)
		switch op := rng.IntN(10); op {
		case 0:
			if err := s.Set(ctx, key, step, ttl); err != nil {
				t.Fatal(err)
			}
			model[full] = invModelEntry{step, expires}
		case 1:
			wrote, err := s.Add(ctx, key, step, ttl)
			if err != nil || wrote == live(full) {
				t.Fatalf("%s: Add wrote=%v err=%v, model live=%v", where, wrote, err, live(full))
			}
			if wrote {
				model[full] = invModelEntry{step, expires}
			}
		case 2:
			var v int
			ok, err := s.Get(ctx, key, &v)
			if err != nil || ok != live(full) || (ok && v != model[full].value) {
				t.Fatalf("%s: Get = %d %v %v, model %+v live=%v", where, v, ok, err, model[full], live(full))
			}
		case 3:
			ok, err := s.Has(ctx, key)
			if err != nil || ok != live(full) {
				t.Fatalf("%s: Has = %v %v, model live=%v", where, ok, err, live(full))
			}
		case 4:
			_, existed := model[full]
			ok, err := s.Delete(ctx, key)
			if err != nil || ok != existed {
				t.Fatalf("%s: Delete = %v %v, model existed=%v", where, ok, err, existed)
			}
			delete(model, full)
		case 5:
			var v int
			ok, err := s.Take(ctx, key, &v)
			if err != nil || ok != live(full) || (ok && v != model[full].value) {
				t.Fatalf("%s: Take = %d %v %v, model %+v live=%v", where, v, ok, err, model[full], live(full))
			}
			if ok {
				delete(model, full)
			}
		case 6:
			want := []string{}
			for k := range model {
				if strings.HasPrefix(k, full) && live(k) {
					want = append(want, fmt.Sprintf("%s=%d", k[len(ns):], model[k].value))
				}
			}
			sort.Strings(want)
			entries, err := s.List(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			got := []string{}
			for _, e := range entries {
				got = append(got, e.Key+"="+string(e.Value))
			}
			// List is in key order; the model's strings sort the same way
			// unless a key is a prefix of another, so compare as sets.
			sort.Strings(got)
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("%s: List = %v, model %v", where, got, want)
			}
			for i := 1; i < len(entries); i++ {
				if entries[i-1].Key >= entries[i].Key {
					t.Fatalf("%s: List is not in key order: %q then %q", where, entries[i-1].Key, entries[i].Key)
				}
			}
		case 7:
			want := int64(0)
			for k := range model {
				if strings.HasPrefix(k, full) {
					want++
					delete(model, k)
				}
			}
			n, err := s.Clear(ctx, key)
			if err != nil || n != want {
				t.Fatalf("%s: Clear = %d %v, model %d", where, n, err, want)
			}
		case 8:
			want := int64(0)
			for k, e := range model {
				if e.expires != 0 && e.expires <= now.Load() {
					want++
					delete(model, k)
				}
			}
			n, err := s.PurgeExpired(ctx)
			if err != nil || n != want {
				t.Fatalf("%s: PurgeExpired = %d %v, model %d", where, n, err, want)
			}
		default:
			now.Add(int64(rng.IntN(80)) - 20) // mostly forwards, sometimes back
		}
	}
	var rows int
	root.db.QueryRow(`SELECT COUNT(*) FROM kv`).Scan(&rows)
	if rows != len(model) {
		t.Fatalf("the table holds %d rows, the model %d", rows, len(model))
	}
}

// Of 64 concurrent callers exactly one wins each atomic operation: one
// Take gets the token, one Add writes, one Claim owns the interval.
func TestInvariantAtomicOperationsHaveOneWinner(t *testing.T) {
	s, _ := invStore(t)
	ctx := t.Context()
	race := func(op func() (bool, error)) int {
		var wins atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := op()
				if err != nil {
					t.Error(err)
				}
				if ok {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		return int(wins.Load())
	}
	s.Set(ctx, "token", "secret", time.Minute)
	if n := race(func() (bool, error) { var v string; return s.Take(ctx, "token", &v) }); n != 1 {
		t.Errorf("%d Takes got the token", n)
	}
	if n := race(func() (bool, error) { return s.Add(ctx, "lock", 1, time.Minute) }); n != 1 {
		t.Errorf("%d Adds wrote", n)
	}
	if n := race(func() (bool, error) { return s.Claim(ctx, "slot", time.Minute) }); n != 1 {
		t.Errorf("%d Claims owned the interval", n)
	}
}

// Claim's boundary: the next claim succeeds exactly one interval after the
// last, not a millisecond earlier, and never while the clock is behind the
// last claim.
func TestInvariantClaimIntervalBoundary(t *testing.T) {
	s, now := invStore(t)
	ctx := t.Context()
	steps := []struct {
		at   int64 // ms after the start
		want bool
	}{
		{0, true}, {0, false}, {59_999, false}, {60_000, true}, {60_001, false},
		{-5_000, false},  // the clock went back
		{119_999, false}, // one ms short of an interval after 60_000
		{120_000, true},
	}
	for i, c := range steps {
		now.Store(invStart + c.at)
		got, err := s.Claim(ctx, "slot", time.Minute)
		if err != nil || got != c.want {
			t.Fatalf("step %d at %+dms: Claim = %v %v, want %v", i, c.at, got, err, c.want)
		}
	}
	var at int64
	if ok, err := s.Get(ctx, "slot", &at); !ok || err != nil || at != 1_700_000_120_000 {
		t.Fatalf("the claim row holds %d %v %v, want the last claim time in Unix ms", at, ok, err)
	}
}

// Expiry is stored as integer Unix milliseconds of the clock plus the ttl.
func TestInvariantExpiryIsUnixMillis(t *testing.T) {
	s, _ := invStore(t)
	ctx := t.Context()
	s.Set(ctx, "a", 1, 90*time.Second)
	s.Set(ctx, "b", 1, 0)
	var got string
	err := s.db.QueryRow(`SELECT group_concat(key || ':' || typeof(expires_at) || ':' || COALESCE(expires_at, 'never'), ' ') FROM (SELECT * FROM kv ORDER BY key)`).Scan(&got)
	if err != nil || got != "a:integer:1700000090000 b:null:never" {
		t.Fatalf("rows = %q %v", got, err)
	}
}

// No call holds a connection while asking for another: 64 goroutines run
// every operation against the pool of 8 and all finish.
func TestInvariantNoPoolDeadlockUnder64Goroutines(t *testing.T) {
	s, _ := invStore(t)
	ctx := t.Context()
	done := make(chan error, 64)
	for g := 0; g < 64; g++ {
		go func() {
			ns := s.Namespace(fmt.Sprintf("g%d", g%8))
			for i := 0; i < 5; i++ {
				key := fmt.Sprintf("k%d", i)
				var v int
				calls := []func() error{
					func() error { return ns.Set(ctx, key, i, time.Minute) },
					func() error { _, err := ns.Get(ctx, key, &v); return err },
					func() error { _, err := ns.Has(ctx, key); return err },
					func() error { _, err := ns.List(ctx, ""); return err },
					func() error { _, err := ns.Add(ctx, key, i, 0); return err },
					func() error { _, err := ns.Claim(ctx, "claim", time.Hour); return err },
					func() error { _, err := ns.Take(ctx, key, &v); return err },
					func() error { _, err := ns.Delete(ctx, key); return err },
					func() error { _, err := ns.Clear(ctx, "k"); return err },
					func() error { _, err := ns.PurgeExpired(ctx); return err },
				}
				for _, call := range calls {
					if err := call(); err != nil {
						done <- err
						return
					}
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
}

// PROPERTY (fuzz): for any key and prefix, in the root and in a namespace,
// Get returns what Set stored, List(prefix) holds the key exactly when the
// key starts with the prefix, and Clear(prefix) removes it exactly then,
// leaving a sentinel outside the prefix alone.
func FuzzKeyAndPrefix(f *testing.F) {
	for _, seed := range [][2]string{
		{"a", "a"}, {"a", ""}, {"", ""}, {"a%", "a"}, {"ab", "a%"}, {"ab", "a_"}, {"a_", "a_"}, {`a\b`, `a\`},
		{"A", "a"}, {"a:b", "a:"}, {"a\x00b", "a\x00"}, {"a\x00b", "a"}, {"a", "a\x00"}, {"\xff", "\xff"}, {"\xff\xff", "\xff"},
		{"a\xffb", "a\xff"}, {"é", "\xc3"}, {"😀", "😀"}, {"b", "a\xff"}, {"\x00", ""}, {"a'b", "a'"}, {"a b", "a "},
	} {
		f.Add(seed[0], seed[1])
	}
	root, _ := invStore(f)
	stores := map[string]*Store{"": root, "ns:": root.Namespace("ns")}
	f.Fuzz(func(t *testing.T, key, prefix string) {
		ctx := t.Context()
		for ns, s := range stores {
			if _, err := root.Clear(ctx, ""); err != nil {
				t.Fatal(err)
			}
			// A sentinel that no prefix of this namespace's keys reaches.
			outside := root
			if ns == "" {
				outside = nil
			}
			if outside != nil {
				outside.Set(ctx, "nr:sentinel", 1, 0)
			}
			if err := s.Set(ctx, key, "v", 0); err != nil {
				t.Fatal(err)
			}
			var v string
			if ok, err := s.Get(ctx, key, &v); !ok || err != nil || v != "v" {
				t.Fatalf("ns %q: Get(%q) after Set = %q %v %v", ns, key, v, ok, err)
			}
			want := strings.HasPrefix(key, prefix)
			entries, err := s.List(ctx, prefix)
			if err != nil {
				t.Fatal(err)
			}
			if listed := len(entries) == 1 && entries[0].Key == key; listed != want || len(entries) > 1 {
				t.Fatalf("ns %q: List(%q) with key %q = %v, want listed=%v", ns, prefix, key, entries, want)
			}
			n, err := s.Clear(ctx, prefix)
			if err != nil || (n == 1) != want || n > 1 {
				t.Fatalf("ns %q: Clear(%q) with key %q = %d %v, want cleared=%v", ns, prefix, key, n, err, want)
			}
			if has, _ := s.Has(ctx, key); has == want {
				t.Fatalf("ns %q: after Clear(%q) Has(%q) = %v", ns, prefix, key, has)
			}
			if outside != nil {
				if has, _ := outside.Has(ctx, "nr:sentinel"); !has {
					t.Fatalf("ns %q: Clear(%q) deleted a key outside the namespace", ns, prefix)
				}
			}
		}
	})
}
