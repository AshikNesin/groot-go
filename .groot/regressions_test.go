package main

// Each bug fixed in the sync tool and the build files, as a property: the
// rule the fix established, checked over generated inputs, not only the
// one case that was reported.

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// randomSegment is a path segment or a glob for one.
func randomSegment(r *rand.Rand, glob bool) string {
	words := []string{"groot", "kit", "core", "web", "vendor", "docs", "app", "cmd", "a", "b.go", "x.ts", "mk"}
	if glob {
		words = append(words, "*", "**", "*.go", "?")
	}
	return words[r.IntN(len(words))]
}

func randomPath(r *rand.Rand, glob bool) string {
	segs := make([]string, 1+r.IntN(4))
	for i := range segs {
		segs[i] = randomSegment(r, glob)
	}
	return strings.Join(segs, "/")
}

// patternsSource is a patterns.go that lists patterns, quoted either way
// Go allows.
func patternsSource(r *rand.Rand, patterns []string) []byte {
	var b strings.Builder
	b.WriteString("package main\n\nvar other = []string{\"not/this\"}\n\nvar syncedPatterns = []string{\n")
	for _, p := range patterns {
		if r.IntN(2) == 0 {
			b.WriteString("\t" + strconv.Quote(p) + ",\n")
		} else {
			b.WriteString("\t`" + p + "`, // a comment\n")
		}
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// Fixed in 50e9b06 (0.3.0): a sync classified with its own copy's list
// alone, so boilerplate a release moved was deleted and not added.
// The rule: a path is synced when this copy's list, the base commit's or
// the target commit's names it, whatever those lists hold, and the lists
// read back from a patterns.go exactly as written.
func TestPropPathSyncedWhenEitherCommitListsIt(t *testing.T) {
	r := rand.New(rand.NewPCG(50, 0xe9b06))
	for i := range 2000 {
		var lists [2][]string
		c := NewClassifier(nil)
		for j := range lists {
			for range r.IntN(5) {
				lists[j] = append(lists[j], randomPath(r, true))
			}
			read := syncedPatternsIn(patternsSource(r, lists[j]))
			if !slices.Equal(read, lists[j]) {
				t.Fatalf("case %d: syncedPatternsIn read %q, the file lists %q", i, read, lists[j])
			}
			c.AddSynced(read...)
		}
		for range 20 {
			p := randomPath(r, false)
			listed := matchAny(syncedPatterns, p) || matchAny(lists[0], p) || matchAny(lists[1], p)
			want := listed && !matchAny(immutablePatterns, p)
			if got := c.Synced(p); got != want {
				t.Fatalf("case %d: Synced(%q) = %v with base %q and target %q, want %v", i, p, got, lists[0], lists[1], want)
			}
			// Adding lists never makes a path this copy syncs stop syncing.
			if NewClassifier(nil).Synced(p) && !c.Synced(p) {
				t.Fatalf("case %d: %q synced before the commits' lists were added, not after", i, p)
			}
		}
	}
}

func repoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Fixed in 45766d9 (0.1.1): groot.mk's first target became what a bare
// `make` ran in a project that includes it.
// The rule: a bare make runs the including Makefile's first target,
// whatever that target is called and wherever the include line stands;
// with no target of its own, or a .DEFAULT_GOAL, that choice holds too.
func TestPropGrootMkNeverChangesTheDefaultGoal(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	mk := repoFile(t, "groot.mk")
	r := rand.New(rand.NewPCG(45766, 0xd9))
	names := []string{"all", "build", "deploy", "x", "help", "run_it", "a.b", "test", "dev", "web-all"} // none is a groot.mk target
	for i := range 40 {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "groot.mk"), []byte(mk), 0o644); err != nil {
			t.Fatal(err)
		}
		first := names[r.IntN(len(names))]
		second := names[r.IntN(len(names))]
		for second == first {
			second = names[r.IntN(len(names))]
		}
		rule := func(n string) string { return fmt.Sprintf("%s:\n\t@echo ran-%s\n", n, n) }
		include := "APP := demo\ninclude groot.mk\n"
		var body, want string
		switch r.IntN(4) {
		case 0: // the include first, as projects have it
			body, want = include+rule(first)+rule(second), "ran-"+first
		case 1: // the include between the targets
			body, want = "APP := demo\n"+rule(first)+"include groot.mk\n"+rule(second), "ran-"+first
		case 2: // the include last
			body, want = "APP := demo\n"+rule(first)+rule(second)+"include groot.mk\n", "ran-"+first
		case 3: // the project names its goal
			body, want = ".DEFAULT_GOAL := "+second+"\n"+include+rule(first)+rule(second), "ran-"+second
		}
		if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("make", "--no-print-directory")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Fatalf("case %d: a bare make printed %q (%v), want %q, for the Makefile:\n%s", i, got, err, want, body)
		}
	}
}

// Fixed in 905e332 (0.3.1): pnpm 11 and later add themselves to the
// lockfile, which --frozen-lockfile refuses, so the install stopped.
// The rule: every file that runs a frozen install tells pnpm to leave the
// lockfile alone, before the install.
func TestPropEveryFrozenInstallKeepsPnpmOutOfTheLockfile(t *testing.T) {
	files := []string{"groot.mk", "Dockerfile"}
	workflows, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range workflows {
		files = append(files, filepath.Join(".github", "workflows", filepath.Base(w)))
	}
	checked := 0
	for _, name := range files {
		b, err := os.ReadFile(filepath.Join("..", name))
		if os.IsNotExist(err) {
			continue // a project may have no Dockerfile
		}
		if err != nil {
			t.Fatal(err)
		}
		set := false
		for n, line := range strings.Split(string(b), "\n") {
			code, _, _ := strings.Cut(line, "#")
			if strings.Contains(code, "pnpm_config_pm_on_fail") && strings.Contains(code, "ignore") {
				set = true
			}
			if strings.Contains(code, "--frozen-lockfile") {
				checked++
				if !set {
					t.Errorf("%s:%d runs a frozen install before pnpm_config_pm_on_fail=ignore is set: pnpm 12 fails it", name, n+1)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no frozen install to check: the test reads the wrong files")
	}
}
