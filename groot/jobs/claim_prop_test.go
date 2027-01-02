package jobs

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

// claim walks the priorities one at a time through jobs_claim_idx and,
// past claimPriorities of them, takes the rest with one sorted statement.
// The rule, either way: it takes the due jobs of the given names, highest
// priority first, then earliest run_at, then oldest, up to the limit, and
// nothing else. Checked against a sort of the same jobs, for queues of 3
// priorities and of 50, with jobs not yet due and jobs of other names.
func TestPropClaimTakesTheFirstDueJobsInOrder(t *testing.T) {
	type key struct {
		priority       int
		runAt, created int64
	}
	r := rand.New(rand.NewPCG(2027, 1))
	for round := range 24 {
		h := newHarness(t)
		q := h.queue()
		now := t0.UnixMilli()
		priorities := 3
		if round%2 == 1 {
			priorities = 50 // more than claimPriorities: the sorted statement finishes
		}
		names := []string{"mine", "yours"}
		if round%4 >= 2 { // more than claimNames: the sorted statement throughout
			for i := range 120 {
				names = append(names, fmt.Sprintf("unused-%d", i))
			}
		}
		var due []key
		for i := range 150 + r.IntN(100) {
			k := key{r.IntN(priorities) - priorities/2, now + int64(r.IntN(40)) - 30, now - int64(r.IntN(40))}
			name := []string{"mine", "yours", "nobody's"}[r.IntN(3)]
			if _, err := h.db.Exec(`INSERT INTO jobs (id, name, state, priority, run_at, created_at) VALUES (?, ?, 'created', ?, ?, ?)`,
				fmt.Sprintf("job-%d", i), name, k.priority, k.runAt, k.created); err != nil {
				t.Fatal(err)
			}
			if name != "nobody's" && k.runAt <= now {
				due = append(due, k)
			}
		}
		slices.SortFunc(due, func(a, b key) int {
			return cmp.Or(cmp.Compare(b.priority, a.priority), cmp.Compare(a.runAt, b.runAt), cmp.Compare(a.created, b.created))
		})
		for len(due) > 0 {
			limit := 1 + r.IntN(40)
			claimed, err := q.claim(h.ctx, names, limit, t0)
			if err != nil {
				t.Fatal(err)
			}
			want := due[:min(limit, len(due))]
			due = due[len(want):]
			var got []key
			for _, j := range claimed {
				if j.State != StateActive || j.Name == "nobody's" {
					t.Fatalf("round %d: claimed %+v", round, j)
				}
				got = append(got, key{j.Priority, j.RunAt.UnixMilli(), j.CreatedAt.UnixMilli()})
			}
			if !slices.Equal(got, want) {
				t.Fatalf("round %d, %d priorities, limit %d:\nclaimed %v\nwant    %v", round, priorities, limit, got, want)
			}
		}
		if claimed, err := q.claim(h.ctx, names, 10, t0); err != nil || len(claimed) != 0 {
			t.Fatalf("round %d: claimed %d jobs that are not due or not ours: %v", round, len(claimed), err)
		}
	}
}
