package kv

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// List and Clear find a prefix's keys as a range of the primary key.
// The rule: they see exactly the keys strings.HasPrefix says start with
// the prefix, in byte order, for any keys and prefix: with %, _, upper
// and lower case, multi-byte characters and the highest code points,
// which have no "next key" one byte up.
func TestPropPrefixIsExactlyHasPrefix(t *testing.T) {
	alphabet := []string{"a", "b", "A", "%", "_", ":", "z", "é", "\u00ff", "\U0010ffff", "~", " ", "\\"}
	r := rand.New(rand.NewPCG(7, 11))
	word := func(max int) string {
		var b strings.Builder
		for range r.IntN(max + 1) {
			b.WriteString(alphabet[r.IntN(len(alphabet))])
		}
		return b.String()
	}
	for round := range 12 {
		root, _ := newStore(t)
		s := root
		if round%2 == 1 {
			s = root.Namespace(word(2))
		}
		ctx := t.Context()
		keys := map[string]bool{}
		for range 40 {
			k := word(4)
			keys[k] = true
			if err := s.Set(ctx, k, 1, 0); err != nil {
				t.Fatal(err)
			}
		}
		// Other namespaces' keys must never show.
		if err := root.Namespace("zz").Set(ctx, "a", 1, 0); err != nil {
			t.Fatal(err)
		}
		for range 25 {
			prefix := word(3)
			var want []string
			for k := range keys {
				if strings.HasPrefix(k, prefix) {
					want = append(want, k)
				}
			}
			slices.Sort(want)
			if round%2 == 0 && strings.HasPrefix("zz:a", prefix) {
				want = append(want, "zz:a")
				slices.Sort(want)
			}
			entries, err := s.List(ctx, prefix)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.Key)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("List(%q) = %q, want %q", prefix, got, want)
			}
		}
		prefix := word(2)
		want := int64(0)
		for k := range keys {
			if strings.HasPrefix(k, prefix) {
				want++
			}
		}
		if round%2 == 0 && strings.HasPrefix("zz:a", prefix) {
			want++
		}
		if n, err := s.Clear(ctx, prefix); err != nil || n != want {
			t.Fatalf("Clear(%q) = %d, %v; want %d", prefix, n, err, want)
		}
		left, err := s.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range left {
			if strings.HasPrefix(e.Key, prefix) {
				t.Fatalf("Clear(%q) left %q", prefix, e.Key)
			}
		}
	}
}

// prefixRange's bounds, for the prefixes whose last bytes are 0xff.
func TestPrefixRangeBounds(t *testing.T) {
	for _, c := range []struct {
		prefix, cond string
		args         []any
	}{
		{"", "key >= ?", []any{""}},
		{"a", "key >= ? AND key < ?", []any{"a", "b"}},
		{"ns:", "key >= ? AND key < ?", []any{"ns:", "ns;"}},
		{"a\xff", "key >= ? AND key < ?", []any{"a\xff", "b"}},
		{"\xff\xff", "key >= ?", []any{"\xff\xff"}},
	} {
		cond, args := prefixRange(c.prefix)
		if cond != c.cond || !slices.Equal(args, c.args) {
			t.Errorf("prefixRange(%q) = %q %q, want %q %q", c.prefix, cond, args, c.cond, c.args)
		}
	}
}
