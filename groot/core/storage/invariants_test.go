package storage

// Implicit invariants of package storage, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY samples generated inputs with a fixed seed or fuzzes
// (evidence), and a TestFixed_ test is an invariant that did
// not hold when the test was written: the code is fixed and the test stays.

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ashiknesin/groot-go/groot/core/api"
	"github.com/ashiknesin/groot-go/groot/core/config"
)

func invLocal(t testing.TB) (*Local, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "uploads")
	l, err := NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, dir
}

func invService(a Adapter) *Service {
	cfg := config.Default(config.Env{Mode: "test"})
	return New(Options{Adapter: a, Config: &cfg, RequireSession: func(next api.HandlerFunc) api.HandlerFunc { return next }})
}

// invClass is the part of an error the Adapter contract names.
func invClass(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrNotFound):
		return "not found"
	case errors.Is(err, ErrInvalidKey):
		return "invalid key"
	}
	return "other: " + err.Error()
}

// Invariant: ValidKey accepts exactly the "/"-separated paths whose
// every segment is non-empty, not "." or ".." and free of "\" and NUL, and such
// a key is already lexically clean, so it names a place under the root.
// EXHAUSTIVE over all 19,531 strings of up to 6 characters from
// {a . / \ NUL}.
func TestInvariant_ValidKeyAcceptsOnlyCleanRelativePaths(t *testing.T) {
	alphabet := []byte{'a', '.', '/', '\\', 0}
	var walk func(prefix []byte, left int)
	count := 0
	walk = func(prefix []byte, left int) {
		count++
		key := string(prefix)
		want := key != ""
		for _, seg := range strings.Split(key, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\\x00") {
				want = false
			}
		}
		if got := ValidKey(key); got != want {
			t.Errorf("ValidKey(%q) = %v, want %v", key, got, want)
		}
		if ValidKey(key) && (path.Clean(key) != key || path.IsAbs(key) || key == ".." || strings.HasPrefix(key, "../") || strings.HasSuffix(key, "/")) {
			t.Errorf("ValidKey accepted %q, which is not a clean relative path", key)
		}
		if folder, ok := NormalizeFolder(key); ok != (strings.Trim(key, "/") == "" || ValidKey(strings.Trim(key, "/"))) ||
			(ok && folder != "" && (!strings.HasSuffix(folder, "/") || !ValidKey(strings.TrimSuffix(folder, "/")))) || (!ok && folder != "") {
			t.Errorf("NormalizeFolder(%q) = %q, %v", key, folder, ok)
		}
		if left == 0 {
			return
		}
		for _, c := range alphabet {
			walk(append(prefix, c), left-1)
		}
	}
	walk(nil, 6)
	if count != 19531 {
		t.Fatalf("walked %d keys", count)
	}
}

// Invariant: no key reaches outside the Local adapter's root: a key is
// refused, or its file is created inside the root and nothing else on
// disk changes. EXHAUSTIVE over the listed traversal spellings
// (including dot look-alikes, which are ordinary names).
func TestInvariant_LocalKeysStayInsideTheRoot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "uploads")
	l, err := NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Put(ctx, "source.txt", strings.NewReader("copied"), ""); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"../secret.txt": "invalid key", "..": "invalid key", "a/../../secret.txt": "invalid key", "a/..": "invalid key",
		"./secret.txt": "invalid key", "/etc/passwd": "invalid key", "//x": "invalid key", "a//b": "invalid key", "a/": "invalid key",
		"": "invalid key", ".": "invalid key", `..\secret.txt`: "invalid key", `a\..\..\secret.txt`: "invalid key", `C:\x`: "invalid key",
		base + "/secret.txt": "invalid key",
		"..secret.txt":       "ok", "...": "ok", "a/...": "ok", "..a/b": "ok", ".hidden": "ok", "a..b/c": "ok",
		"\u2024\u2024/secret.txt": "ok", "\uff0e\uff0e/secret.txt": "ok", "\u2025/secret.txt": "ok", "%2e%2e/secret.txt": "ok", "..%2fsecret.txt": "ok",
		"~/secret.txt": "ok", "C:/secret.txt": "ok", "a b/c d.txt": "ok", "\u00e9/\U0001F600.txt": "ok",
	} {
		_, err := l.Put(ctx, key, strings.NewReader("written"), "")
		if got := invClass(err); got != want {
			t.Errorf("Put(%q): %s, want %s", key, got, want)
			continue
		}
		if err == nil {
			b, rerr := os.ReadFile(filepath.Join(root, filepath.FromSlash(key)))
			if rerr != nil || string(b) != "written" {
				t.Errorf("Put(%q) did not write inside the root: %q, %v", key, b, rerr)
			}
		}
		for op, err := range map[string]error{
			"Head":   func() error { _, err := l.Head(ctx, key); return err }(),
			"Open":   func() error { rc, _, err := l.Open(ctx, key); closeIf(rc); return err }(),
			"Copy":   l.Copy(ctx, "source.txt", key),
			"Delete": l.Delete(ctx, []string{key}),
		} {
			if got := invClass(err); got != want {
				t.Errorf("%s(%q): %s, want %s", op, key, got, want)
			}
		}
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) != 2 {
		t.Fatalf("outside the root: %v, %v", entries, err)
	}
	if b, err := os.ReadFile(filepath.Join(base, "secret.txt")); err != nil || string(b) != "secret" {
		t.Fatalf("the file outside the root is now %q, %v", b, err)
	}
}

func closeIf(rc io.ReadCloser) {
	if rc != nil {
		rc.Close()
	}
}

// FuzzLocalKeyNeverEscapes: whatever the key, Local touches nothing
// outside its root, accepts only ValidKey keys, and reads back what it
// wrote. PROPERTY (fuzzing).
func FuzzLocalKeyNeverEscapes(f *testing.F) {
	for _, s := range []string{"a.txt", "a/b/c.txt", "../x", "a/../../x", "/abs", `a\b`, "a\x00b", "..", "...", "a//b", "a/./b", "\xff\xfe", "\u2024\u2024/x",
		strings.Repeat("d/", 40) + "f", strings.Repeat("n", 300), "a\nb", " ", "-rf", "con", "a/b/", "0/\x00"} {
		f.Add(s, "body")
	}
	ctx := context.Background()
	f.Fuzz(func(t *testing.T, key, body string) {
		base := t.TempDir()
		if err := os.WriteFile(filepath.Join(base, "secret.txt"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "uploads")
		l, err := NewLocal(root)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		_, err = l.Put(ctx, key, strings.NewReader(body), "")
		putErr := err
		if err == nil {
			if !ValidKey(key) {
				t.Fatalf("Put accepted %q", key)
			}
			got, obj, rerr := ReadAll(ctx, l, key)
			if rerr != nil || string(got) != body || obj.Key != key || obj.Size != int64(len(body)) {
				t.Fatalf("Put(%q) then read: %q %+v %v", key, got, obj, rerr)
			}
			if _, serr := os.Stat(filepath.Join(root, filepath.FromSlash(key))); serr != nil {
				t.Fatalf("Put(%q) wrote nothing under the root: %v", key, serr)
			}
		} else if errors.Is(err, ErrInvalidKey) == ValidKey(key) {
			t.Fatalf("Put(%q): %v, but ValidKey is %v", key, err, ValidKey(key))
		}
		_ = l.Copy(ctx, key, key+".copy")
		_ = l.Delete(ctx, []string{key, key + ".copy"})
		entries, err := os.ReadDir(base)
		if err != nil || len(entries) != 2 {
			t.Fatalf("after key %q the parent of the root holds %v, %v", key, entries, err)
		}
		if b, err := os.ReadFile(filepath.Join(base, "secret.txt")); err != nil || string(b) != "secret" {
			t.Fatalf("after key %q the file outside the root is %q, %v", key, b, err)
		}
		if putErr != nil && !errors.Is(putErr, ErrInvalidKey) {
			return // a name the file system refuses (too long, or taken by a folder)
		}
		if left, err := os.ReadDir(root); err != nil || len(left) != 0 {
			t.Fatalf("after deleting %q the root still holds %v, %v", key, left, err)
		}
	})
}

// Fixed; this did not hold: ValidKey passes a key holding a NUL byte, which no
// file system stores. On Local the Put fails with an untyped error (a
// 500 from PUT /files/rename with newPath "a/\u0000", not the 400
// "Invalid file path"), and the folder it made first stays behind,
// empty and unlisted, so a later file named "a" cannot be stored.
func TestFixed_LocalFailedPutLeavesAFolder(t *testing.T) {
	ctx := context.Background()
	local, dir := invLocal(t)
	put(t, local, "source.txt", "x", "")
	err := invService(local).RenameFile(ctx, "source.txt", "a/\x00")
	if err == nil || api.AsError(err).Status != 400 {
		t.Errorf("rename to a key with a NUL byte: status %d, %v", api.AsError(err).Status, err)
	}
	if _, err := local.Put(ctx, "a", strings.NewReader("x"), ""); err != nil {
		left, _ := os.ReadDir(dir)
		t.Errorf("after the failed Put of a/NUL, a file named a: %v (the root holds %v)", err, left)
	}
}

// invSnapshot is everything an adapter shows for a set of questions.
func invSnapshot(t *testing.T, a Adapter, universe []string) string {
	t.Helper()
	ctx := context.Background()
	var b strings.Builder
	for _, key := range universe {
		obj, err := a.Head(ctx, key)
		body, robj, rerr := ReadAll(ctx, a, key)
		fmt.Fprintf(&b, "head %s: %s %s %d | read: %s %q %d\n", key, invClass(err), obj.Key, obj.Size, invClass(rerr), body, robj.Size)
		if (err == nil) != (obj.LastModified != nil) {
			t.Fatalf("%s: Head(%q) = %+v, %v", a.Name(), key, obj, err)
		}
	}
	for _, opts := range []ListOptions{
		{}, {Delimiter: "/"}, {Prefix: "docs/"}, {Prefix: "docs/", Delimiter: "/"}, {Prefix: "docs"}, {Prefix: "docs", Delimiter: "/"},
		{Prefix: "docs/sub/", Delimiter: "/"}, {Prefix: "do", Delimiter: "/"}, {Prefix: "docs/r"}, {Prefix: "nope/"}, {Prefix: "/"}, {Prefix: "docs//"},
		{Prefix: "../"}, {Prefix: "docs/../"}, {Prefix: "a.txt"}, {Prefix: "a.txt/"}, {Delimiter: "."}, {Prefix: "docs/", Delimiter: "s"},
	} {
		for _, limit := range []int{0, 1, 3, 5000} {
			opts.Limit, opts.Cursor = limit, ""
			for page := 0; ; page++ {
				res, err := a.List(ctx, opts)
				fmt.Fprintf(&b, "list %q %q limit %d page %d: %s", opts.Prefix, opts.Delimiter, limit, page, invClass(err))
				for _, o := range res.Objects {
					fmt.Fprintf(&b, " %s(%d)", o.Key, o.Size)
				}
				fmt.Fprintf(&b, " prefixes %q cursor %q\n", res.Prefixes, res.Cursor)
				if res.Cursor == "" || page > 50 {
					break
				}
				opts.Cursor = res.Cursor
			}
		}
	}
	return b.String()
}

// Invariant: the Memory and Local adapters are the same object store:
// after any sequence of Put, Copy and Delete over valid keys, every
// Head, Open and List (18 prefix and delimiter shapes x 4 limits, paged
// to the end) answers identically, content types aside (Local derives
// them from the extension, as documented, so a Copy to another extension
// differs). PROPERTY: a differential test over
// 25 seeded sequences of 30 operations on a 12-key universe in which no
// key is a folder of another.
func TestInvariant_MemoryAndLocalAgree(t *testing.T) {
	ctx := context.Background()
	universe := []string{"a.txt", "B.TXT", "b.json", "docs/report.pdf", "docs/notes.txt", "docs/sub/a.txt", "docs/sub/deep/x.html",
		"docs-old/z.svg", "docs.txt", "d/.keep", "\u00e9t\u00e9/\U0001F600.png", "with space/f 1.csv"}
	for seed := uint64(0); seed < 25; seed++ {
		rng := rand.New(rand.NewPCG(seed, 31))
		mem := NewMemory(nil)
		local, _ := invLocal(t)
		pick := func() string { return universe[rng.IntN(len(universe))] }
		var trail []string
		for step := 0; step < 30; step++ {
			var op string
			var errM, errL error
			switch rng.IntN(6) {
			case 0, 1, 2:
				key := pick()
				body := strings.Repeat(string(rune('a'+rng.IntN(26))), rng.IntN(5)*rng.IntN(400))
				op = fmt.Sprintf("Put(%q, %d bytes)", key, len(body))
				var om, ol Object
				om, errM = mem.Put(ctx, key, strings.NewReader(body), ContentTypeOf(key))
				ol, errL = local.Put(ctx, key, strings.NewReader(body), ContentTypeOf(key))
				if om.Key != ol.Key || om.Size != ol.Size || om.ContentType != ol.ContentType {
					t.Fatalf("seed %d: %s returned %+v and %+v", seed, op, om, ol)
				}
			case 3:
				from, to := pick(), pick()
				op = fmt.Sprintf("Copy(%q, %q)", from, to)
				errM, errL = mem.Copy(ctx, from, to), local.Copy(ctx, from, to)
			default:
				keys := []string{pick(), pick()}
				op = fmt.Sprintf("Delete(%q)", keys)
				errM, errL = mem.Delete(ctx, keys), local.Delete(ctx, keys)
			}
			trail = append(trail, op)
			if invClass(errM) != invClass(errL) {
				t.Fatalf("seed %d after %v: memory %v, local %v", seed, trail, errM, errL)
			}
			if step%5 != 4 {
				continue
			}
			if m, l := invSnapshot(t, mem, universe), invSnapshot(t, local, universe); m != l {
				ml, ll := strings.Split(m, "\n"), strings.Split(l, "\n")
				for i := range ml {
					if i >= len(ll) || ml[i] != ll[i] {
						t.Fatalf("seed %d after %v, the adapters differ:\nmemory: %s\nlocal:  %s", seed, trail, ml[i], ll[min(i, len(ll)-1)])
					}
				}
			}
		}
	}
}

// Fixed; this did not hold: the two adapters disagree on a key that is not a clean
// path. Local refuses it everywhere with ErrInvalidKey; Memory checks it
// only in Put and as Copy's destination, so Head, Open and Copy's source
// report "not found" and Delete reports success. A test written against
// Memory does not see the error the app gets from Local.
func TestFixed_AdaptersDisagreeOnInvalidKeys(t *testing.T) {
	ctx := context.Background()
	mem := NewMemory(nil)
	local, _ := invLocal(t)
	for _, key := range []string{"../x", "a//b", "/abs", "a/", ""} {
		for op, run := range map[string]func(a Adapter) error{
			"Head":      func(a Adapter) error { _, err := a.Head(ctx, key); return err },
			"Open":      func(a Adapter) error { rc, _, err := a.Open(ctx, key); closeIf(rc); return err },
			"Delete":    func(a Adapter) error { return a.Delete(ctx, []string{key}) },
			"Copy from": func(a Adapter) error { return a.Copy(ctx, key, "to.txt") },
		} {
			if m, l := invClass(run(mem)), invClass(run(local)); m != l {
				t.Errorf("%s(%q): memory says %q, local says %q", op, key, m, l)
			}
		}
	}
}

// A known difference between the adapters, kept: Local keeps objects as
// files, and a file system has one name for a file or a folder, so
// "notes" and "notes/…" cannot both exist there. Memory, like an object
// store, keeps both. Local's refusal is ErrNameTaken, a 409 that says so,
// and not the file system's own error as a 500; nothing is left behind.
func TestKnownDifference_LocalFileAndFolderCannotShareAName(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		a      Adapter
		status int // 0: both are kept
	}{{NewMemory(nil), 0}, {func() Adapter { l, _ := invLocal(t); return l }(), 409}} {
		check := func(what string, err error) {
			t.Helper()
			switch {
			case c.status == 0 && err != nil:
				t.Errorf("%s: %s: %v", c.a.Name(), what, err)
			case c.status != 0 && (!errors.Is(err, ErrNameTaken) || api.AsError(err).Status != c.status ||
				api.AsError(err).Message != "A file and a folder cannot have the same name"):
				t.Errorf("%s: %s: %v, want ErrNameTaken as a %d", c.a.Name(), what, err, c.status)
			}
		}
		if _, err := c.a.Put(ctx, "notes", strings.NewReader("a file"), ""); err != nil {
			t.Fatal(err)
		}
		_, err := invService(c.a).CreateFolder(ctx, "notes/")
		check("a folder beside the file of the same name", err)
		if _, err := c.a.Put(ctx, "dir/file.txt", strings.NewReader("x"), ""); err != nil {
			t.Fatal(err)
		}
		_, err = c.a.Put(ctx, "dir", strings.NewReader("a file"), "")
		check("a file named like an existing folder", err)
		want := "dir/file.txt,notes"
		if c.status == 0 {
			want = "dir,dir/file.txt,notes,notes/" + FolderMarker
		}
		res, err := c.a.List(ctx, ListOptions{})
		if err != nil || strings.ReplaceAll(keys(res.Objects), " ", ",") != want {
			t.Errorf("%s: holds %q (%v), want %q", c.a.Name(), keys(res.Objects), err, want)
		}
	}
}

// Fixed; this did not hold: Local cannot store a name the file system can hold
// when it is within 21 bytes of the 255-byte limit: the temporary file
// it writes first is named key + "." + 16 hex digits + ".tmp".
func TestFixed_LocalRefusesLongNames(t *testing.T) {
	ctx := context.Background()
	local, dir := invLocal(t)
	for _, n := range []int{234, 235, 255} {
		name := strings.Repeat("n", n-4) + ".txt"
		if err := os.WriteFile(filepath.Join(dir, "probe-"+name[6:]), nil, 0o644); err != nil {
			t.Skipf("this file system refuses a %d-byte name itself: %v", n, err)
		}
		if _, err := local.Put(ctx, name, strings.NewReader("x"), ""); err != nil {
			t.Errorf("a %d-byte file name: %v", n, errors.Unwrap(err))
		}
	}
}

// invBlocking is a body that stops half-way until released.
type invBlocking struct {
	sent    bool
	reached chan struct{}
	release chan struct{}
}

func (b *invBlocking) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "half of the "), nil
	}
	close(b.reached)
	<-b.release
	return 0, io.EOF
}

// Fixed; this did not hold: an object exists only once its Put has finished, but
// Local lists (and serves, and folder-deletes) the temporary file of an
// upload still in flight, as "<key>.<hex>.tmp". One left behind by a
// crash stays listed for good. Memory shows nothing until Put returns.
func TestFixed_LocalListsInFlightUploads(t *testing.T) {
	ctx := context.Background()
	for _, a := range []Adapter{NewMemory(nil), func() Adapter { l, _ := invLocal(t); return l }()} {
		body := &invBlocking{reached: make(chan struct{}), release: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			_, err := a.Put(ctx, "docs/big.bin", body, "")
			done <- err
		}()
		<-body.reached
		res, err := a.List(ctx, ListOptions{})
		close(body.release)
		if perr := <-done; perr != nil || err != nil {
			t.Fatalf("%s: put %v, list %v", a.Name(), perr, err)
		}
		if len(res.Objects) != 0 {
			t.Errorf("%s: while docs/big.bin was still uploading, List showed %s", a.Name(), keys(res.Objects))
		}
		after, _ := a.List(ctx, ListOptions{})
		if keys(after.Objects) != "docs/big.bin" {
			t.Errorf("%s: after the upload List shows %q", a.Name(), keys(after.Objects))
		}
	}
}

// Invariant: paging a listing loses and repeats nothing: for every
// prefix, delimiter and limit, the pages joined are the one-page
// listing, entries ascend in byte order across pages, no page is over
// its limit, and only the last page has no cursor. EXHAUSTIVE over 7
// prefixes x 3 delimiters x limits 1..20 on a fixed 19-key store, for
// both adapters.
func TestInvariant_ListPagingIsLossless(t *testing.T) {
	ctx := context.Background()
	stored := []string{"a", "a.txt", "a0", "b/1", "b/2", "b/c/1", "b/c/2", "b/c/d/1", "b0", "b1/x", "c", "d/e/f/g", "d/e/f/h", "d/e/i", "d/j", "z", "B/1", "\u00e9/1", "b.d/e"}
	adapters(t, func(t *testing.T, a Adapter) {
		for _, k := range stored {
			put(t, a, k, k, "")
		}
		for _, prefix := range []string{"", "b", "b/", "b/c/", "d/e/", "a", "nope"} {
			for _, delimiter := range []string{"", "/", "."} {
				whole, err := a.List(ctx, ListOptions{Prefix: prefix, Delimiter: delimiter})
				if err != nil || whole.Cursor != "" {
					t.Fatalf("%q %q: %+v %v", prefix, delimiter, whole, err)
				}
				var wantEntries []string
				for _, o := range whole.Objects {
					wantEntries = append(wantEntries, o.Key)
				}
				wantEntries = append(wantEntries, whole.Prefixes...)
				sort.Strings(wantEntries)
				// The definition, restated: keys under the prefix, cut at the
				// first delimiter after it.
				seen := map[string]bool{}
				for _, k := range stored {
					if !strings.HasPrefix(k, prefix) {
						continue
					}
					entry := k
					if i := strings.Index(k[len(prefix):], delimiter); delimiter != "" && i >= 0 {
						entry = k[:len(prefix)+i+len(delimiter)]
					}
					seen[entry] = true
				}
				var defined []string
				for e := range seen {
					defined = append(defined, e)
				}
				sort.Strings(defined)
				if !reflect.DeepEqual(wantEntries, defined) {
					t.Fatalf("%q %q lists %q, the definition gives %q", prefix, delimiter, wantEntries, defined)
				}
				for limit := 1; limit <= 20; limit++ {
					var got []string
					opts := ListOptions{Prefix: prefix, Delimiter: delimiter, Limit: limit}
					for page := 0; ; page++ {
						res, err := a.List(ctx, opts)
						if err != nil || len(res.Objects)+len(res.Prefixes) > limit {
							t.Fatalf("%q %q limit %d page %d: %d entries, %v", prefix, delimiter, limit, page, len(res.Objects)+len(res.Prefixes), err)
						}
						var entries []string
						for _, o := range res.Objects {
							entries = append(entries, o.Key)
						}
						entries = append(entries, res.Prefixes...)
						sort.Strings(entries)
						got = append(got, entries...)
						if res.Cursor == "" {
							break
						}
						if len(entries) != limit || res.Cursor != entries[len(entries)-1] || page > len(stored) {
							t.Fatalf("%q %q limit %d page %d: cursor %q after %q", prefix, delimiter, limit, page, res.Cursor, entries)
						}
						opts.Cursor = res.Cursor
					}
					if !reflect.DeepEqual(got, wantEntries) || !sort.StringsAreSorted(got) {
						t.Fatalf("%q %q limit %d: pages give %q, want %q", prefix, delimiter, limit, got, wantEntries)
					}
				}
			}
		}
		if _, err := a.List(ctx, ListOptions{Limit: -1}); err == nil {
			t.Error("a negative limit was accepted")
		}
	})
}

// Invariant: a page never holds more than MaxListLimit entries, whatever
// limit is asked. EXHAUSTIVE over limits 0, 1000, 1001 and 1<<30 on a
// 1001-object store.
func TestInvariant_ListLimitIsCapped(t *testing.T) {
	ctx := context.Background()
	m := NewMemory(nil)
	for i := 0; i < MaxListLimit+1; i++ {
		put(t, m, fmt.Sprintf("k%04d", i), "", "")
	}
	for _, limit := range []int{0, MaxListLimit, MaxListLimit + 1, 1 << 30} {
		res, err := m.List(ctx, ListOptions{Limit: limit})
		if err != nil || len(res.Objects) != 1000 || res.Cursor != "k0999" {
			t.Fatalf("limit %d: %d objects, cursor %q, %v", limit, len(res.Objects), res.Cursor, err)
		}
		next, err := m.List(ctx, ListOptions{Limit: limit, Cursor: res.Cursor})
		if err != nil || keys(next.Objects) != "k1000" || next.Cursor != "" {
			t.Fatalf("limit %d, second page: %s %q %v", limit, keys(next.Objects), next.Cursor, err)
		}
	}
}

// Invariant: Put then Open returns the same bytes and the size Put
// reported, Put replaces, and the reader an Open returned keeps the
// bytes it opened even when the key is replaced or deleted meanwhile.
// PROPERTY over seeded random bodies (0 bytes to 1 MiB), both adapters.
func TestInvariant_PutThenOpenReturnsTheBytes(t *testing.T) {
	ctx := context.Background()
	adapters(t, func(t *testing.T, a Adapter) {
		rng := rand.New(rand.NewPCG(33, 34))
		for i, size := range []int{0, 1, 2, 511, 512, 513, 4095, 4096, 4097, 65536, 1 << 20, 0, 7} {
			body := make([]byte, size)
			for j := range body {
				body[j] = byte(rng.UintN(256))
			}
			key := fmt.Sprintf("bin/f%d.bin", i%3)
			obj, err := a.Put(ctx, key, bytes.NewReader(body), "")
			if err != nil || obj.Key != key || obj.Size != int64(size) || obj.ContentType != "application/octet-stream" {
				t.Fatalf("Put %d bytes: %+v, %v", size, obj, err)
			}
			got, robj, err := ReadAll(ctx, a, key)
			if err != nil || !bytes.Equal(got, body) || robj.Size != int64(size) {
				t.Fatalf("read back %d bytes: %d bytes, %+v, %v", size, len(got), robj, err)
			}
			rc, _, err := a.Open(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if i%2 == 0 {
				put(t, a, key, "replaced", "")
			} else if err := a.Delete(ctx, []string{key}); err != nil {
				t.Fatal(err)
			}
			held, err := io.ReadAll(rc)
			rc.Close()
			if err != nil || !bytes.Equal(held, body) {
				t.Fatalf("an open reader of %d bytes read %d bytes after the key changed, %v", size, len(held), err)
			}
		}
	})
}

// Invariant: Copy makes `to` an independent copy of `from`: same bytes,
// `from` untouched, a missing source is ErrNotFound and leaves `to` as
// it was, and copying a key onto itself keeps it. EXHAUSTIVE over the
// cases, both adapters.
func TestInvariant_CopySemantics(t *testing.T) {
	ctx := context.Background()
	adapters(t, func(t *testing.T, a Adapter) {
		put(t, a, "src.txt", "source", "text/plain")
		put(t, a, "dst/old.txt", "old", "text/plain")
		read := func(key string) string {
			b, _, err := ReadAll(ctx, a, key)
			return string(b) + "|" + invClass(err)
		}
		if err := a.Copy(ctx, "missing.txt", "dst/old.txt"); !errors.Is(err, ErrNotFound) || read("dst/old.txt") != "old|ok" {
			t.Errorf("copy of a missing source: %v, destination %q", err, read("dst/old.txt"))
		}
		if err := a.Copy(ctx, "src.txt", "dst/old.txt"); err != nil || read("dst/old.txt") != "source|ok" || read("src.txt") != "source|ok" {
			t.Errorf("overwrite: %v, %q, %q", err, read("dst/old.txt"), read("src.txt"))
		}
		if err := a.Copy(ctx, "src.txt", "new/deep/copy.txt"); err != nil || read("new/deep/copy.txt") != "source|ok" {
			t.Errorf("copy into new folders: %v, %q", err, read("new/deep/copy.txt"))
		}
		put(t, a, "src.txt", "changed", "text/plain")
		if read("new/deep/copy.txt") != "source|ok" {
			t.Errorf("the copy followed its source: %q", read("new/deep/copy.txt"))
		}
		if err := a.Copy(ctx, "src.txt", "src.txt"); err != nil || read("src.txt") != "changed|ok" {
			t.Errorf("copy onto itself: %v, %q", err, read("src.txt"))
		}
		if err := a.Copy(ctx, "src.txt", "../out.txt"); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("copy to an invalid key: %v", err)
		}
	})
}

// Invariant: the service's folder operations cut at the "/" of the
// folder they were given: deleting, listing or zipping "a/" never
// touches "ab/…", the file "a" or "a.txt"; rename moves exactly one key.
// EXHAUSTIVE over the listed neighbours, both adapters.
func TestInvariant_FolderOperationsStopAtTheSlash(t *testing.T) {
	ctx := context.Background()
	adapters(t, func(t *testing.T, a Adapter) {
		svc := invService(a)
		for _, k := range []string{"a/1.txt", "a/b/2.txt", "a/.keep", "ab/3.txt", "a.txt", "a-b/4.txt", "A/5.txt", "z/a/6.txt"} {
			put(t, a, k, k, "")
		}
		all := func() string {
			res, err := a.List(ctx, ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return keys(res.Objects)
		}
		files, err := svc.ListFiles(ctx, "a/")
		var names []string
		for _, f := range files {
			names = append(names, fmt.Sprintf("%s|%s|%v", f.Key, f.Name, f.IsDirectory))
		}
		if err != nil || strings.Join(names, " ") != "a/b/|b|true a/.keep|.keep|false a/1.txt|1.txt|false" {
			t.Errorf("ListFiles(a/) = %q, %v", names, err)
		}
		z, err := svc.FolderZip(ctx, "a/")
		var members []string
		for _, e := range z.Entries {
			members = append(members, e.Name)
		}
		if err != nil || z.FileName != "a.zip" || strings.Join(members, " ") != "a/ a/1.txt a/b/2.txt" {
			t.Errorf("FolderZip(a/) = %q %q, %v", z.FileName, members, err)
		}
		if err := svc.RenameFile(ctx, "a/1.txt", "a/b/1-moved.txt"); err != nil {
			t.Fatal(err)
		}
		if got := all(); got != "A/5.txt,a-b/4.txt,a.txt,a/.keep,a/b/1-moved.txt,a/b/2.txt,ab/3.txt,z/a/6.txt" {
			t.Errorf("after the rename: %s", got)
		}
		if err := svc.RenameFile(ctx, "a/1.txt", "x.txt"); api.AsError(err).Status != 404 || api.AsError(err).Message != "Source file not found: a/1.txt" {
			t.Errorf("rename of a missing file: %v", err)
		}
		n, err := svc.DeleteFolder(ctx, "a/")
		if err != nil || n != 3 {
			t.Errorf("DeleteFolder(a/) = %d, %v", n, err)
		}
		if got := all(); got != "A/5.txt,a-b/4.txt,a.txt,ab/3.txt,z/a/6.txt" {
			t.Errorf("after deleting a/: %s", got)
		}
		if n, err := svc.DeleteFolder(ctx, "a/"); err != nil || n != 0 {
			t.Errorf("DeleteFolder(a/) again = %d, %v", n, err)
		}
		if _, err := svc.FolderZip(ctx, "a/"); api.AsError(err).Status != 404 || api.AsError(err).Message != "Folder not found: a/" {
			t.Errorf("FolderZip of a deleted folder: %v", err)
		}
	})
}

// Invariant: ListFiles is one total order, the same on every adapter:
// folders first, then files, each by lower-cased name and then by byte
// order. PROPERTY over 40 seeded shuffles of insertion order.
func TestInvariant_ListFilesOrderIsDeterministic(t *testing.T) {
	ctx := context.Background()
	names := []string{"b.txt", "B.txt", "a.txt", "A.txt", "_x", "10", "9", "Z/f", "z/f", "m/f", "M/f", "\u00e9.txt", "e.txt", "E/f"}
	const want = "E/ M/ m/ Z/ z/ 10 9 _x A.txt a.txt B.txt b.txt e.txt \u00e9.txt"
	for seed := uint64(0); seed < 40; seed++ {
		rng := rand.New(rand.NewPCG(seed, 35))
		order := rng.Perm(len(names))
		adapters(t, func(t *testing.T, a Adapter) {
			for _, i := range order {
				put(t, a, "f/"+names[i], "", "")
			}
			files, err := invService(a).ListFiles(ctx, "f/")
			var got []string
			for _, f := range files {
				name := f.Name
				if f.IsDirectory {
					name += "/"
					if f.LastModified != nil || f.Size != 0 {
						t.Errorf("folder %+v", f)
					}
				} else if f.LastModified == nil {
					t.Errorf("file %+v has no lastModified", f)
				}
				got = append(got, name)
			}
			if err != nil || strings.Join(got, " ") != want {
				t.Fatalf("seed %d: %q, %v; want %q", seed, strings.Join(got, " "), err, want)
			}
		})
	}
}

type invCount struct{ n int64 }

func (c *invCount) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// Invariant: ZipSize is the exact number of bytes ZipWrite produces (the
// Content-Length sent before the body), for any mix of files, empty
// files, directories, Unicode names and dates. PROPERTY over 300 seeded
// entry lists; EXHAUSTIVE at the entry-count edge (65534, 65535: the
// ZIP64 end record appears; 65536: refused).
func TestInvariant_ZipSizeIsWhatZipWriteWrites(t *testing.T) {
	rng := rand.New(rand.NewPCG(37, 38))
	runes := []rune("ab/ .-_\u00e9\u4e16\U0001F600")
	dates := []*time.Time{nil, ptr(time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)), ptr(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)),
		ptr(time.Date(2026, 1, 2, 3, 4, 5, 678e6, time.FixedZone("x", 3600))), ptr(time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC))}
	for i := 0; i < 300; i++ {
		entries := make([]ZipEntry, rng.IntN(12))
		bodies := map[string][]byte{}
		for j := range entries {
			name := []rune(fmt.Sprintf("%d-", j))
			for k := rng.IntN(20); k > 0; k-- {
				name = append(name, runes[rng.IntN(len(runes))])
			}
			e := ZipEntry{Name: strings.TrimRight(string(name), "/"), LastModified: dates[rng.IntN(len(dates))]}
			switch rng.IntN(4) {
			case 0:
				e.Name += "/"
			case 1:
			default:
				e.Size = int64(rng.IntN(3000))
			}
			e.Key = e.Name
			bodies[e.Key] = bytes.Repeat([]byte{byte(j)}, int(e.Size))
			entries[j] = e
		}
		want, err := ZipSize(entries)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := ZipWrite(&out, entries, func(e ZipEntry) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodies[e.Key])), nil
		}); err != nil {
			t.Fatal(err)
		}
		if int64(out.Len()) != want {
			t.Fatalf("entries %+v: ZipSize %d, ZipWrite wrote %d", entries, want, out.Len())
		}
		zr, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
		if err != nil || len(zr.File) != len(entries) {
			t.Fatalf("the archive does not read back: %v", err)
		}
		for j, f := range zr.File {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			if f.Name != entries[j].Name || !bytes.Equal(b, bodies[entries[j].Key]) || f.Method != zip.Store {
				t.Fatalf("member %d is %q with %d bytes, want %q with %d", j, f.Name, len(b), entries[j].Name, entries[j].Size)
			}
		}
	}
	for _, n := range []int{65534, 65535} {
		entries := make([]ZipEntry, n)
		for i := range entries {
			entries[i] = ZipEntry{Name: fmt.Sprintf("d/%d/", i)}
		}
		want, err := ZipSize(entries)
		var out invCount
		if werr := ZipWrite(&out, entries, nil); err != nil || werr != nil || out.n != want {
			t.Errorf("%d entries: ZipSize %d (%v), ZipWrite wrote %d (%v)", n, want, err, out.n, werr)
		}
	}
	var limit *ZipLimitError
	if _, err := ZipSize(make([]ZipEntry, 65536)); !errors.As(err, &limit) {
		t.Errorf("65536 entries: %v", err)
	}
	for _, c := range []struct {
		size int64
		ok   bool
	}{{0xffffffff - 22 - 30 - 46 - 18 - 16 - 2 - 1, true}, {0xffffffff - 22 - 30 - 46 - 18 - 16 - 2, false}} {
		_, err := ZipSize([]ZipEntry{{Name: "f", Size: c.size}})
		if (err == nil) != c.ok {
			t.Errorf("one file of %d bytes: %v, want ok=%v", c.size, err, c.ok)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// Invariant: a Content-Disposition file name can never end the header
// or its quoted string: the output is printable ASCII with no CR, LF or
// inner quote, and the encoded form decodes back to the name.
// EXHAUSTIVE over every byte value in three positions, and every BMP
// code point for encodeURIComponent against its definition.
func TestInvariant_DispositionFileNameIsHeaderSafe(t *testing.T) {
	for b := 0; b < 256; b++ {
		for _, name := range []string{string([]byte{byte(b)}), "a" + string([]byte{byte(b)}) + "z.txt", string([]byte{byte(b), byte(b)}) + ".txt"} {
			out := DispositionFileName(name)
			for i := 0; i < len(out); i++ {
				if out[i] < 0x20 || out[i] > 0x7e {
					t.Fatalf("DispositionFileName(%q) = %q holds byte %#x", name, out, out[i])
				}
			}
			cleaned := strings.NewReplacer("\r", "", "\n", "", `"`, "").Replace(name)
			if plain, ok := strings.CutPrefix(out, `filename="`); ok && !strings.Contains(out, "filename*=") {
				if plain != cleaned+`"` {
					t.Fatalf("DispositionFileName(%q) = %q", name, out)
				}
				continue
			}
			enc, ok := strings.CutPrefix(out, `filename="download"; filename*=UTF-8''`)
			dec, err := url.PathUnescape(enc)
			if !ok || err != nil || dec != cleaned || strings.ContainsAny(enc, `" ;,\`) {
				t.Fatalf("DispositionFileName(%q) = %q, decoding to %q, %v", name, out, dec, err)
			}
		}
	}
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	for r := rune(0); r <= 0xffff; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue
		}
		want := string(r)
		if !strings.ContainsRune(unreserved, r) {
			want = ""
			var buf [utf8.UTFMax]byte
			for _, c := range buf[:utf8.EncodeRune(buf[:], r)] {
				want += "%" + strings.ToUpper(fmt.Sprintf("%02x", c))
			}
		}
		if got := encodeURIComponent(string(r)); got != want {
			t.Fatalf("encodeURIComponent(U+%04X) = %q, want %q", r, got, want)
		}
	}
	for name, want := range map[string]string{
		"report.pdf":           `filename="report.pdf"`,
		"a\"b\r\nc.txt":        `filename="abc.txt"`,
		"r\u00e9sum\u00e9.pdf": `filename="download"; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf`,
		"a b;c.txt":            `filename="a b;c.txt"`,
		"tab\there":            `filename="download"; filename*=UTF-8''tab%09here`,
		"":                     `filename=""`,
	} {
		if got := DispositionFileName(name); got != want {
			t.Errorf("DispositionFileName(%q) = %q, want %q", name, got, want)
		}
	}
}

// Invariant: every content type Local can derive from an extension that
// a browser would run script for is served as an attachment, and text
// gets a charset exactly once. EXHAUSTIVE over the extension table and
// the listed types.
func TestInvariant_ActiveContentIsNeverInline(t *testing.T) {
	for ext, want := range map[string]struct {
		contentType string
		active      bool
	}{
		"pdf": {"application/pdf", false}, "json": {"application/json", false}, "csv": {"text/csv", false}, "txt": {"text/plain", false},
		"jpg": {"image/jpeg", false}, "jpeg": {"image/jpeg", false}, "png": {"image/png", false}, "gif": {"image/gif", false},
		"svg": {"image/svg+xml", true}, "html": {"text/html", true}, "xml": {"application/xml", true},
		"htm": {"application/octet-stream", false}, "js": {"application/octet-stream", false}, "": {"application/octet-stream", false},
	} {
		for _, name := range []string{"file." + ext, "FILE." + strings.ToUpper(ext), "a.b/c.d." + ext} {
			ct := ContentTypeOf(name)
			if ct != want.contentType || IsActiveContentType(ct) != want.active {
				t.Errorf("%s: %s, active %v; want %s, active %v", name, ct, IsActiveContentType(ct), want.contentType, want.active)
			}
		}
	}
	if len(extensionTypes) != 11 {
		t.Errorf("the extension table has %d entries: extend this test", len(extensionTypes))
	}
	for ct, want := range map[string]bool{
		"text/html": true, "TEXT/HTML; charset=utf-8": true, "application/xhtml+xml": true, "image/svg+xml": true, "text/xml": true,
		"application/javascript": true, "text/javascript": true, "application/x-javascript": true, "application/atom+xml": true,
		"text/plain": false, "application/json": false, "image/png": false, "application/octet-stream": false, "": false,
	} {
		if got := IsActiveContentType(ct); got != want {
			t.Errorf("IsActiveContentType(%q) = %v, want %v", ct, got, want)
		}
	}
	for ct, want := range map[string]string{
		"text/plain": "text/plain; charset=utf-8", "TEXT/CSV": "TEXT/CSV; charset=utf-8", "text/plain; charset=latin1": "text/plain; charset=latin1",
		"text/html;CHARSET=utf-8": "text/html;CHARSET=utf-8", "application/json": "application/json", "": "", "image/png": "image/png",
	} {
		got := withTextCharset(ct)
		if got != want || withTextCharset(got) != got {
			t.Errorf("withTextCharset(%q) = %q, then %q; want %q", ct, got, withTextCharset(got), want)
		}
	}
}

// FuzzNormalizeFolder: folder normalisation never panics, is idempotent,
// and yields "" or a valid key followed by one "/". PROPERTY (fuzzing).
func FuzzNormalizeFolder(f *testing.F) {
	for _, s := range []string{"", "/", "//", "a", "/a/", "a/b/", "//a//", "a//b", "../a", "a/..", `a\b`, ".", "a/./b", " ", "a/ /b", "\x00", "\u00e9/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		folder, ok := NormalizeFolder(raw)
		if !ok {
			if folder != "" {
				t.Fatalf("NormalizeFolder(%q) = %q, false", raw, folder)
			}
			return
		}
		if folder != "" && (!strings.HasSuffix(folder, "/") || !ValidKey(strings.TrimSuffix(folder, "/"))) {
			t.Fatalf("NormalizeFolder(%q) = %q", raw, folder)
		}
		if again, ok2 := NormalizeFolder(folder); !ok2 || again != folder {
			t.Fatalf("NormalizeFolder(%q) = %q, then %q, %v", raw, folder, again, ok2)
		}
		if folder != "" && !ValidKey(folder+FolderMarker) {
			t.Fatalf("the marker of %q is not a valid key", folder)
		}
	})
}
