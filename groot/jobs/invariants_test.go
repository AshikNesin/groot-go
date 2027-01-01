package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/api"
)

// The package's implicit invariants, each proved or refuted by a test.
// The level is in each comment: EXHAUSTIVE (the whole finite domain is
// enumerated: a proof for that domain), PROPERTY (generated inputs:
// evidence) or a literal case. TestFixed_* tests are invariants that did
// not hold when they were written: each is the minimal input, and the code
// is fixed.

// ---- the state machine -------------------------------------------------

// invEvent is one thing that can happen to a job: an operator action or a tick.
type invEvent string

const (
	evTickOK      invEvent = "tick(handler succeeds)"
	evTickFail    invEvent = "tick(handler fails)"
	evTickTimeout invEvent = "tick(after ActiveTimeout)"
	invGone       State    = "gone"    // the row is deleted
	invRefused    State    = "refused" // the action answers JOB_ACTION_NOT_ALLOWED
)

var invEvents = []invEvent{"retry", "rerun", "resume", "cancel", "delete", evTickOK, evTickFail, evTickTimeout}

// invModel is the whole transition relation, written out: state × event →
// next state. retry_limit is 0, so a failed attempt is final.
var invModel = map[State]map[invEvent]State{
	StateCreated: {
		"retry": invRefused, "rerun": invRefused, "resume": invRefused, "cancel": StateCancelled, "delete": invGone,
		evTickOK: StateCompleted, evTickFail: StateFailed, evTickTimeout: StateCompleted,
	},
	StateActive: {
		"retry": invRefused, "rerun": invRefused, "resume": invRefused, "cancel": StateCancelled, "delete": invGone,
		evTickOK: StateActive, evTickFail: StateActive, evTickTimeout: StateFailed,
	},
	StateCompleted: {
		"retry": invRefused, "rerun": StateCompleted, "resume": invRefused, "cancel": invRefused, "delete": invGone,
		evTickOK: StateCompleted, evTickFail: StateCompleted, evTickTimeout: StateCompleted,
	},
	StateFailed: {
		"retry": StateCreated, "rerun": StateFailed, "resume": invRefused, "cancel": invRefused, "delete": invGone,
		evTickOK: StateFailed, evTickFail: StateFailed, evTickTimeout: StateFailed,
	},
	StateCancelled: {
		"retry": StateCreated, "rerun": invRefused, "resume": StateCreated, "cancel": invRefused, "delete": invGone,
		evTickOK: StateCancelled, evTickFail: StateCancelled, evTickTimeout: StateCancelled,
	},
}

// invRowProblem is the representation invariant of a jobs row: which
// columns are set in which state.
func invRowProblem(j Job) string {
	switch {
	case !ValidState(string(j.State)):
		return "unknown state"
	case j.State == StateCreated && (j.StartedAt != nil || j.CompletedAt != nil):
		return "a created job has started_at or completed_at"
	case j.State == StateActive && (j.StartedAt == nil || j.CompletedAt != nil):
		return "an active job needs started_at and no completed_at"
	case IsTerminal(j.State) && j.CompletedAt == nil:
		return "a finished job has no completed_at"
	case j.State == StateCompleted && j.Error != nil:
		return "a completed job has an error"
	case j.State == StateFailed && j.Error == nil:
		return "a failed job has no error"
	case j.RetryCount < 0 || j.RetryCount > j.RetryLimit:
		return "retry_count is outside 0..retry_limit"
	}
	return ""
}

// invMachine drives one job through events with the real queue. Two queues
// share the database, as two processes would: the worker holds the job
// active inside a blocked handler, the operator applies the events.
type invMachine struct {
	t        *testing.T
	h        *harness
	worker   *Queue
	operator *Queue
	fail     atomic.Bool
	entered  chan struct{}
	release  chan struct{}
}

func newInvMachine(t *testing.T) *invMachine {
	m := &invMachine{t: t, h: newHarness(t), entered: make(chan struct{}, 1)}
	m.worker, m.operator = m.h.queue(), m.h.queue()
	m.worker.Register("job", func(ctx context.Context, job *Context) error {
		m.entered <- struct{}{}
		<-m.release
		return nil
	})
	m.operator.Register("job", func(ctx context.Context, job *Context) error {
		if m.fail.Load() {
			return errors.New("boom")
		}
		return nil
	})
	return m
}

func (m *invMachine) tick(q *Queue) {
	m.t.Helper()
	if _, err := q.Tick(m.h.ctx, TickOptions{SkipHousekeeping: true}); err != nil {
		m.t.Fatal(err)
	}
}

// start puts a fresh job in state using only the queue's own API. For
// active it returns the function that lets the blocked handler finish.
func (m *invMachine) start(state State) (id string, finish func()) {
	m.t.Helper()
	id = mustAdd(m.t, m.operator, "job", map[string]int{"n": 1}, SendOptions{RetryLimit: Int(0), Priority: Int(3)})
	finish = func() {}
	switch state {
	case StateCreated:
	case StateActive:
		m.release = make(chan struct{})
		done := make(chan struct{})
		go func() { m.tick(m.worker); close(done) }()
		<-m.entered
		release := m.release
		finish = func() { close(release); <-done }
	case StateCompleted:
		m.fail.Store(false)
		m.tick(m.operator)
	case StateFailed:
		m.fail.Store(true)
		m.tick(m.operator)
	case StateCancelled:
		if err := m.operator.Cancel(m.h.ctx, id); err != nil {
			m.t.Fatal(err)
		}
	}
	return id, finish
}

// state reads the job's state from the database (invGone: no row) and
// checks the row invariant.
func (m *invMachine) state(id, where string) State {
	m.t.Helper()
	j, err := m.operator.Get(m.h.ctx, id)
	if err != nil {
		m.t.Fatal(err)
	}
	if j == nil {
		return invGone
	}
	if p := invRowProblem(*j); p != "" {
		m.t.Fatalf("%s: %s: %+v", where, p, *j)
	}
	return j.State
}

// apply runs one event and returns the state the model says follows.
func (m *invMachine) apply(id string, from State, ev invEvent, where string) State {
	m.t.Helper()
	switch ev {
	case evTickOK, evTickFail:
		m.fail.Store(ev == evTickFail)
		m.tick(m.operator)
	case evTickTimeout:
		m.fail.Store(false)
		m.h.clock.add(m.h.cfg.Jobs.ActiveTimeout + time.Second)
		m.tick(m.operator)
	default:
		action := Action(ev)
		got, err := m.operator.Apply(m.h.ctx, id, action)
		if from == invGone {
			if apiCode(err) != "JOB_NOT_FOUND" {
				m.t.Fatalf("%s: %s on a deleted job = %v, want JOB_NOT_FOUND", where, ev, err)
			}
			return invGone
		}
		allowed := slices.Contains(AllowedActions(from), action)
		if allowed != (err == nil) {
			m.t.Fatalf("%s: AllowedActions(%s) = %v but %s answered %v", where, from, AllowedActions(from), ev, err)
		}
		if !allowed {
			var e *api.Error
			if !errors.As(err, &e) || e.Status != 400 || e.Code != "JOB_ACTION_NOT_ALLOWED" {
				m.t.Fatalf("%s: refused %s = %v, want 400 JOB_ACTION_NOT_ALLOWED", where, ev, err)
			}
			return from
		}
		if action == ActionRerun {
			// The copy is a new created job; the original is untouched.
			if got.ID == id || got.State != StateCreated || got.Name != "job" || string(got.Data) != `{"n":1}` ||
				got.Priority != 3 || got.RetryLimit != 0 || got.RetryCount != 0 {
				m.t.Fatalf("%s: rerun copy = %+v", where, *got)
			}
			if _, err := m.operator.Apply(m.h.ctx, got.ID, ActionDelete); err != nil {
				m.t.Fatal(err)
			}
		}
	}
	if from == invGone {
		return invGone
	}
	return invModel[from][ev]
}

// EXHAUSTIVE: every state × every event moves the job exactly where the
// lifecycle table says, AllowedActions agrees with what Apply accepts, a
// refusal changes nothing, and the row's columns fit its state: checked
// for every pair of events from every state (5 × 8² runs). Every state is
// a starting state, so one event already covers the whole relation; the
// second shows no step leaves hidden damage behind.
func TestInvariantStateMachineExhaustive(t *testing.T) {
	m := newInvMachine(t)
	const depth = 2
	runs := 0
	for _, initial := range States {
		seq := make([]invEvent, depth)
		var walk func(i int)
		walk = func(i int) {
			if i < depth {
				for _, ev := range invEvents {
					seq[i] = ev
					walk(i + 1)
				}
				return
			}
			runs++
			m.h.clock.set(t0)
			id, finish := m.start(initial)
			where := fmt.Sprintf("%s %v", initial, seq)
			if got := m.state(id, where); got != initial {
				t.Fatalf("%s: setup reached %s", where, got)
			}
			state := initial
			for step, ev := range seq {
				before, _ := m.operator.Get(m.h.ctx, id)
				next := m.apply(id, state, ev, where)
				refused := next == invRefused
				if refused {
					next = state
				}
				if got := m.state(id, where); got != next {
					t.Fatalf("%s: step %d %s from %s reached %s, want %s", where, step, ev, state, got, next)
				}
				if refused {
					after, _ := m.operator.Get(m.h.ctx, id)
					a, _ := json.Marshal(after)
					b, _ := json.Marshal(before)
					if string(a) != string(b) {
						t.Fatalf("%s: refused %s changed the row: %s → %s", where, ev, b, a)
					}
				}
				state = next
			}
			// The handler that held the job active now returns: its write
			// lands only if its attempt is still the current one.
			finish()
			if initial == StateActive && state == StateActive {
				state = StateCompleted
			}
			if got := m.state(id, where); got != state {
				t.Fatalf("%s: after the first handler returned the job is %s, want %s", where, got, state)
			}
			if state != invGone {
				if err := m.operator.Delete(m.h.ctx, id); err != nil {
					t.Fatal(err)
				}
			}
		}
		walk(0)
	}
	if runs != 320 {
		t.Fatalf("ran %d sequences, want 320", runs)
	}
	// No delete path leaves a row behind: no job, and no orphaned log line.
	var jobsLeft, logsLeft int
	if err := m.h.db.QueryRow(`SELECT (SELECT COUNT(*) FROM jobs), (SELECT COUNT(*) FROM job_logs)`).Scan(&jobsLeft, &logsLeft); err != nil {
		t.Fatal(err)
	}
	if jobsLeft != 0 || logsLeft != 0 {
		t.Fatalf("after deleting every job: %d jobs, %d log rows left", jobsLeft, logsLeft)
	}
}

// EXHAUSTIVE: the lifecycle tables are closed and agree with each other:
// every action has an AllowedFrom entry made of real states, delete is
// allowed everywhere, terminal states are exactly the three finished ones,
// and AllowedActions is this literal table.
func TestInvariantLifecycleTables(t *testing.T) {
	want := map[State]string{
		StateCreated:   "cancel,delete",
		StateActive:    "cancel,delete",
		StateCompleted: "rerun,delete",
		StateFailed:    "retry,rerun,delete",
		StateCancelled: "retry,resume,delete",
	}
	if len(States) != 5 || len(Actions) != 5 || len(AllowedFrom) != 5 {
		t.Fatalf("%d states, %d actions, %d AllowedFrom entries", len(States), len(Actions), len(AllowedFrom))
	}
	for _, s := range States {
		names := []string{}
		for _, a := range AllowedActions(s) {
			names = append(names, string(a))
		}
		if got := strings.Join(names, ","); got != want[s] {
			t.Errorf("AllowedActions(%s) = %s, want %s", s, got, want[s])
		}
		if !ValidState(string(s)) {
			t.Errorf("ValidState(%s) = false", s)
		}
	}
	for _, a := range Actions {
		from, ok := AllowedFrom[a]
		if !ok || len(from) == 0 {
			t.Errorf("%s has no AllowedFrom entry", a)
		}
		for _, s := range from {
			if !slices.Contains(States, s) {
				t.Errorf("AllowedFrom[%s] names %q, not a state", a, s)
			}
		}
	}
	terminal := map[State]bool{StateCreated: false, StateActive: false, StateCompleted: true, StateFailed: true, StateCancelled: true}
	for s, want := range terminal {
		if IsTerminal(s) != want {
			t.Errorf("IsTerminal(%s) = %v", s, !want)
		}
	}
	// An action outside the table is refused from every state.
	for _, s := range States {
		if CanApply("explode", s) {
			t.Errorf("CanApply(explode, %s)", s)
		}
	}
}

// ---- the queue ---------------------------------------------------------

// Under concurrency a job is claimed by at most one worker: eight queues
// (eight processes) tick one database until it is empty and every job's
// handler runs exactly once, as attempt 1.
func TestInvariantClaimIsExclusiveAcrossWorkers(t *testing.T) {
	h := newHarness(t)
	const workers, total = 8, 120
	var mu sync.Mutex
	runs := map[string]int{}
	attempts := map[int]int{}
	queues := make([]*Queue, workers)
	for i := range queues {
		queues[i] = h.queue()
		queues[i].Register("work", func(ctx context.Context, job *Context) error {
			mu.Lock()
			runs[job.ID]++
			attempts[job.Attempt]++
			mu.Unlock()
			return nil
		})
	}
	ids := make([]string, total)
	for i := range ids {
		ids[i] = mustAdd(t, queues[0], "work", nil, SendOptions{})
	}
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for _, q := range queues {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				r, err := q.Tick(h.ctx, TickOptions{Limit: 7, SkipHousekeeping: true})
				if err != nil {
					errs <- err
					return
				}
				if r.Claimed == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(runs) != total || attempts[1] != total || len(attempts) != 1 {
		t.Fatalf("%d jobs ran (want %d), attempts %v", len(runs), total, attempts)
	}
	for _, id := range ids {
		if runs[id] != 1 {
			t.Fatalf("job %s ran %d times", id, runs[id])
		}
	}
	stats, err := queues[0].Stats(h.ctx)
	if err != nil || stats[StateCompleted] != total || stats[StateCreated] != 0 || stats[StateActive] != 0 {
		t.Fatalf("stats = %v %v", stats, err)
	}
}

// PROPERTY (seeded): jobs run in priority DESC, run_at ASC, created_at ASC
// order whatever the batch size, and a job whose run_at is after now never
// runs.
func TestInvariantClaimOrder(t *testing.T) {
	for _, limit := range []int{1, 7, 100} {
		h := newHarness(t)
		q := h.queue()
		var order []string
		q.Register("work", func(ctx context.Context, job *Context) error {
			order = append(order, job.ID)
			return nil
		})
		rng := rand.New(rand.NewPCG(1, uint64(limit)))
		type entry struct {
			id       string
			priority int
			runAt    time.Time
			seq      int
		}
		var due []entry
		future := map[string]bool{}
		end := t0.Add(time.Second) // the time of the ticks
		for i := 0; i < 60; i++ {
			h.clock.set(t0.Add(time.Duration(i) * time.Millisecond)) // created_at is distinct
			e := entry{priority: rng.IntN(5) - 2, runAt: end.Add(time.Duration(rng.IntN(7)-4) * time.Minute), seq: i}
			e.id = mustAdd(t, q, "work", nil, SendOptions{Priority: Int(e.priority), RunAt: e.runAt})
			if e.runAt.After(end) {
				future[e.id] = true
			} else {
				due = append(due, e)
			}
		}
		h.clock.set(end)
		sort.SliceStable(due, func(i, j int) bool {
			a, b := due[i], due[j]
			if a.priority != b.priority {
				return a.priority > b.priority
			}
			if !a.runAt.Equal(b.runAt) {
				return a.runAt.Before(b.runAt)
			}
			return a.seq < b.seq
		})
		for {
			r, err := q.Tick(h.ctx, TickOptions{Limit: limit, SkipHousekeeping: true})
			if err != nil {
				t.Fatal(err)
			}
			if r.Claimed == 0 {
				break
			}
			if r.Claimed > limit {
				t.Fatalf("limit %d: one tick claimed %d", limit, r.Claimed)
			}
		}
		if len(order) != len(due) {
			t.Fatalf("limit %d: %d jobs ran, %d were due (%d in the future)", limit, len(order), len(due), len(future))
		}
		for i, id := range order {
			if future[id] {
				t.Fatalf("limit %d: job %s ran before its run_at", limit, id)
			}
			if id != due[i].id {
				t.Fatalf("limit %d: position %d ran %s, want %s (priority %d, run_at %s)", limit, i, id, due[i].id, due[i].priority, due[i].runAt)
			}
		}
	}
}

// The run_at boundary: a job due exactly now runs; one due a millisecond
// later does not.
func TestInvariantRunAtBoundary(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	q.Register("work", func(ctx context.Context, job *Context) error { return nil })
	now := mustAdd(t, q, "work", nil, SendOptions{RunAt: t0})
	later := mustAdd(t, q, "work", nil, SendOptions{RunAt: t0.Add(time.Millisecond)})
	if r := mustTick(t, q); r.Claimed != 1 || r.Completed != 1 {
		t.Fatalf("tick = %+v", r)
	}
	if mustGet(t, q, now).State != StateCompleted || mustGet(t, q, later).State != StateCreated {
		t.Fatalf("states = %s, %s", mustGet(t, q, now).State, mustGet(t, q, later).State)
	}
}

// EXHAUSTIVE for retry_limit 0..5: a job that always fails runs exactly
// retry_limit + 1 times, as attempts 1, 2, …, never before its backoff
// ends; each backoff is delay × 2^retries; retry_count never passes
// retry_limit.
func TestInvariantAttemptsNeverExceedLimit(t *testing.T) {
	wantBackoff := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second}
	for limit := 0; limit <= 5; limit++ {
		h := newHarness(t)
		q := h.queue()
		var attempts []int
		q.Register("flaky", func(ctx context.Context, job *Context) error {
			attempts = append(attempts, job.Attempt)
			return errors.New("boom")
		})
		id := mustAdd(t, q, "flaky", nil, SendOptions{RetryLimit: Int(limit), RetryDelaySeconds: Int(10)})
		for round := 0; round < 20; round++ {
			r := mustTick(t, q)
			j := mustGet(t, q, id)
			if p := invRowProblem(j); p != "" {
				t.Fatalf("limit %d: %s: %+v", limit, p, j)
			}
			if j.State != StateCreated {
				break
			}
			if r.Retried != 1 {
				t.Fatalf("limit %d: tick = %+v", limit, r)
			}
			if got := j.RunAt.Sub(h.clock.now()); got != wantBackoff[j.RetryCount-1] {
				t.Fatalf("limit %d: backoff before retry %d = %s, want %s", limit, j.RetryCount, got, wantBackoff[j.RetryCount-1])
			}
			h.clock.set(j.RunAt.Add(-time.Millisecond))
			if r := mustTick(t, q); r.Claimed != 0 {
				t.Fatalf("limit %d: ran a millisecond before its backoff ended: %+v", limit, r)
			}
			h.clock.set(j.RunAt)
		}
		j := mustGet(t, q, id)
		wantAttempts := []int{1, 2, 3, 4, 5, 6}[:limit+1]
		if j.State != StateFailed || j.RetryCount != limit || !slices.Equal(attempts, wantAttempts) {
			t.Fatalf("limit %d: state %s, retry_count %d, attempts %v, want failed, %d, %v", limit, j.State, j.RetryCount, attempts, limit, wantAttempts)
		}
		// More ticks never run a failed job again.
		h.clock.add(48 * time.Hour)
		if r := mustTick(t, q); r.Claimed != 0 || len(attempts) != limit+1 {
			t.Fatalf("limit %d: a failed job ran again: %+v", limit, r)
		}
	}
}

// PROPERTY over the API's domain (retryDelaySeconds 0..365 days: a dense
// sample; retry count 0..100, all of them): the backoff is never negative,
// never above MaxRetryDelay, and never shrinks as retries go up.
func TestInvariantRetryDelayMonotonicAndCapped(t *testing.T) {
	delays := []int{maxDelaySeconds, maxDelaySeconds - 1, 86400, 86399, 86401, 43200, 43201}
	for d := 0; d <= 4096; d++ {
		delays = append(delays, d)
	}
	for d := 4096; d < maxDelaySeconds; d = d*3/2 + 1 {
		delays = append(delays, d)
	}
	for _, d := range delays {
		prev := time.Duration(0)
		for count := 0; count <= maxRetries; count++ {
			got := RetryDelayFor(d, count)
			if got < 0 || got > 24*time.Hour || got < prev {
				t.Fatalf("RetryDelayFor(%d, %d) = %s after %s", d, count, got, prev)
			}
			prev = got
		}
		if first := RetryDelayFor(d, 0); first != min(time.Duration(d)*time.Second, 24*time.Hour) {
			t.Fatalf("RetryDelayFor(%d, 0) = %s", d, first)
		}
	}
}

// At most one created/active job per name + singleton key, under
// concurrency: 32 racing Adds all get the same job.
func TestInvariantSingletonUnderConcurrency(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	const n = 32
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], errs[i] = q.Add(h.ctx, "sync", map[string]int{"i": i}, SendOptions{SingletonKey: "tenant-1"})
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] || ids[i] == "" {
			t.Fatalf("add %d = %q %v, first = %q", i, ids[i], errs[i], ids[0])
		}
	}
	var rows int
	h.db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("%d rows, want 1", rows)
	}
	// Another key and another name are separate jobs.
	if other := mustAdd(t, q, "sync", nil, SendOptions{SingletonKey: "tenant-2"}); other == ids[0] {
		t.Fatal("another key returned the same job")
	}
	if other := mustAdd(t, q, "sync2", nil, SendOptions{SingletonKey: "tenant-1"}); other == ids[0] {
		t.Fatal("another name returned the same job")
	}
}

// Fixed; this did not hold: Apply answers success, JOB_NOT_FOUND or
// JOB_ACTION_NOT_ALLOWED, never a raw database error. Retrying (or
// resuming) a cancelled job whose singleton key a newer job now holds is
// allowed by the state table but trips jobs_singleton_idx, and the SQLite
// error reaches the caller: a 500 from POST /jobs/{id}/retry.
func TestFixed_RetryUnderHeldSingletonKeyIsARawError(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	old := mustAdd(t, q, "sync", nil, SendOptions{SingletonKey: "k"})
	if err := q.Cancel(h.ctx, old); err != nil {
		t.Fatal(err)
	}
	if holder := mustAdd(t, q, "sync", nil, SendOptions{SingletonKey: "k"}); holder == old {
		t.Fatal("the cancelled job still holds the key")
	}
	for _, action := range []Action{ActionRetry, ActionResume} {
		_, err := q.Apply(h.ctx, old, action)
		var e *api.Error
		if err != nil && (!errors.As(err, &e) || e.Status >= 500) {
			t.Errorf("%s = %v; want success or a 4xx *api.Error", action, err)
		}
	}
	// The index did hold: still one created/active job for the key.
	var live int
	h.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE singleton_key = 'k' AND state IN ('created', 'active')`).Scan(&live)
	if live != 1 {
		t.Fatalf("%d live jobs hold the key", live)
	}
}

// A racing writer is never overwritten: a handler whose job is cancelled
// while it runs does not turn it completed, and its output is dropped.
func TestInvariantFinishDoesNotOverwriteACancel(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	q.Register("work", func(ctx context.Context, job *Context) error {
		if err := q.Cancel(ctx, job.ID); err != nil {
			return err
		}
		job.Output = "done"
		return nil
	})
	id := mustAdd(t, q, "work", nil, SendOptions{})
	if r := mustTick(t, q); r.Claimed != 1 || r.Completed != 0 || r.Failed != 0 || r.Retried != 0 {
		t.Fatalf("tick = %+v", r)
	}
	if j := mustGet(t, q, id); j.State != StateCancelled || j.Output != nil {
		t.Fatalf("job = %+v", j)
	}
}

// No delete leaves orphaned log rows, even when the job is deleted while
// its handler is still writing them.
func TestInvariantDeleteMidRunLeavesNoLogs(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	for _, fail := range []bool{false, true} {
		q.Register("work", func(ctx context.Context, job *Context) error {
			if err := q.Delete(ctx, job.ID); err != nil {
				return err
			}
			job.Logger.Info("written after the delete")
			if fail {
				return errors.New("boom")
			}
			return nil
		})
		mustAdd(t, q, "work", nil, SendOptions{})
		mustTick(t, q)
		var jobsLeft, logsLeft int
		h.db.QueryRow(`SELECT (SELECT COUNT(*) FROM jobs), (SELECT COUNT(*) FROM job_logs)`).Scan(&jobsLeft, &logsLeft)
		if jobsLeft != 0 || logsLeft != 0 {
			t.Fatalf("handler fails=%v: %d jobs, %d log rows left", fail, jobsLeft, logsLeft)
		}
	}
}

// ---- the tick ----------------------------------------------------------

// A schedule fire is enqueued once however many processes tick: eight
// queues tick at the same instant, twice, and one job exists; fires missed
// while nothing ticked collapse into one more.
func TestInvariantScheduleFiresOncePerTickAcrossWorkers(t *testing.T) {
	h := newHarness(t)
	queues := make([]*Queue, 8)
	for i := range queues {
		queues[i] = h.queue()
	}
	if _, err := queues[0].Schedule(h.ctx, "digest", nil, "* * * * *", "UTC"); err != nil {
		t.Fatal(err)
	}
	tickAll := func() int {
		scheduled := make([]int, len(queues))
		var wg sync.WaitGroup
		for i, q := range queues {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := q.Tick(h.ctx, TickOptions{SkipHousekeeping: true})
				if err != nil {
					t.Error(err)
				}
				scheduled[i] = r.Scheduled
			}()
		}
		wg.Wait()
		sum := 0
		for _, n := range scheduled {
			sum += n
		}
		return sum
	}
	count := func() int {
		var n int
		h.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE name = 'digest'`).Scan(&n)
		return n
	}
	if n := tickAll(); n != 0 || count() != 0 {
		t.Fatalf("before the first fire: scheduled %d, jobs %d", n, count())
	}
	h.clock.set(t0.Add(90 * time.Second)) // one fire (10:01) is due
	if n := tickAll(); n != 1 || count() != 1 {
		t.Fatalf("first fire: scheduled %d, jobs %d", n, count())
	}
	if n := tickAll(); n != 0 || count() != 1 {
		t.Fatalf("same instant again: scheduled %d, jobs %d", n, count())
	}
	h.clock.set(t0.Add(30 * time.Minute)) // 28 fires were missed
	if n := tickAll(); n != 1 || count() != 2 {
		t.Fatalf("missed fires: scheduled %d, jobs %d", n, count())
	}
	// The clock going backwards fires nothing.
	h.clock.set(t0.Add(10 * time.Minute))
	if n := tickAll(); n != 0 || count() != 2 {
		t.Fatalf("clock went back: scheduled %d, jobs %d", n, count())
	}
}

// A tick is idempotent on a settled queue: with nothing due, ticking again
// changes no row.
func TestInvariantTickIsIdempotentWhenNothingIsDue(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	q.Register("ok", func(ctx context.Context, job *Context) error { return nil })
	q.Register("bad", func(ctx context.Context, job *Context) error { return errors.New("boom") })
	mustAdd(t, q, "ok", nil, SendOptions{})
	mustAdd(t, q, "bad", nil, SendOptions{RetryLimit: Int(1), RetryDelaySeconds: Int(60)})
	mustAdd(t, q, "ok", nil, SendOptions{DelaySeconds: 3600})
	cancelled := mustAdd(t, q, "ok", nil, SendOptions{DelaySeconds: 3600})
	if err := q.Cancel(h.ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	mustTick(t, q)
	dump := func() string {
		var out string
		err := h.db.QueryRow(`SELECT group_concat(line, char(10)) FROM (
			SELECT id || '|' || state || '|' || retry_count || '|' || run_at || '|' || COALESCE(started_at, '') || '|' ||
				COALESCE(completed_at, '') || '|' || COALESCE(error, '') AS line FROM jobs ORDER BY id)`).Scan(&out)
		if err != nil {
			t.Fatal(err)
		}
		var logs int
		h.db.QueryRow(`SELECT COUNT(*) FROM job_logs`).Scan(&logs)
		return out + "\nlogs=" + strconv.Itoa(logs)
	}
	before := dump()
	for i := 0; i < 3; i++ {
		if r := mustTick(t, q); r != (TickResult{}) {
			t.Fatalf("tick %d = %+v, want nothing", i, r)
		}
	}
	if after := dump(); after != before {
		t.Fatalf("ticks changed the tables:\n%s\n→\n%s", before, after)
	}
}

// The ActiveTimeout boundary: a job active for exactly the timeout is left
// alone; a millisecond more and it is timed out.
func TestInvariantActiveTimeoutBoundary(t *testing.T) {
	m := newInvMachine(t)
	id, finish := m.start(StateActive)
	m.h.clock.set(t0.Add(m.h.cfg.Jobs.ActiveTimeout))
	m.tick(m.operator)
	if j := mustGet(t, m.operator, id); j.State != StateActive {
		t.Fatalf("at the timeout: %s", j.State)
	}
	m.h.clock.add(time.Millisecond)
	m.tick(m.operator)
	j := mustGet(t, m.operator, id)
	if j.State != StateFailed || j.Error == nil || *j.Error != "Timed out while active" {
		t.Fatalf("past the timeout: %+v", j)
	}
	finish()
	if j := mustGet(t, m.operator, id); j.State != StateFailed {
		t.Fatalf("the late handler overwrote the timeout: %s", j.State)
	}
}

// ---- timestamps ----------------------------------------------------------

// Every timestamp column holds integer Unix milliseconds of the clock, and
// every time on the wire is a JavaScript ISO string with milliseconds.
func TestInvariantTimestampsAreMillisInDBAndISOOnWire(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	// The clock has sub-millisecond digits: they are dropped, not rounded.
	h.clock.set(t0.Add(1999 * time.Microsecond))
	q.Register("work", func(ctx context.Context, job *Context) error { return nil })
	id := mustAdd(t, q, "work", nil, SendOptions{})
	if _, err := q.Schedule(h.ctx, "work", nil, "* * * * * *", "UTC"); err != nil {
		t.Fatal(err)
	}
	h.clock.set(t0.Add(5*time.Second + 1999*time.Microsecond))
	if r := mustTick(t, q); r.Scheduled != 1 || r.Completed != 2 {
		t.Fatalf("tick = %+v", r)
	}
	for query, want := range map[string]string{
		`SELECT typeof(run_at) || typeof(created_at) || typeof(started_at) || typeof(completed_at) FROM jobs WHERE id = '` + id + `'`: "integerintegerintegerinteger",
		`SELECT run_at || ',' || created_at || ',' || started_at || ',' || completed_at FROM jobs WHERE id = '` + id + `'`:            "1797760800001,1797760800001,1797760805001,1797760805001",
		`SELECT typeof(created_at) || typeof(updated_at) || typeof(last_run_at) FROM job_schedules`:                                   "integerintegerinteger",
		`SELECT created_at || ',' || updated_at || ',' || last_run_at FROM job_schedules`:                                             "1797760800001,1797760800001,1797760805001",
		`SELECT group_concat(DISTINCT typeof(timestamp) || ':' || timestamp) FROM job_logs`:                                           "integer:1797760805001",
	} {
		var got string
		if err := h.db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q %v, want %q", query, got, err, want)
		}
	}
	raw, err := json.Marshal(mustGet(t, q, id))
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	json.Unmarshal(raw, &wire)
	for field, want := range map[string]string{
		"runAt": "2026-12-20T10:00:00.001Z", "createdAt": "2026-12-20T10:00:00.001Z",
		"startedAt": "2026-12-20T10:00:05.001Z", "completedAt": "2026-12-20T10:00:05.001Z",
	} {
		if wire[field] != want {
			t.Errorf("wire %s = %v, want %s", field, wire[field], want)
		}
	}
	schedules, _ := q.Schedules(h.ctx)
	raw, _ = json.Marshal(schedules[0])
	if want := `{"name":"work","cron":"* * * * * *","data":null,"timezone":"UTC","lastRunAt":"2026-12-20T10:00:05.001Z","createdAt":"2026-12-20T10:00:00.001Z","updatedAt":"2026-12-20T10:00:00.001Z"}`; string(raw) != want {
		t.Errorf("wire schedule = %s", raw)
	}
	logs, _ := q.Logs(h.ctx, id, 0, 1)
	raw, _ = json.Marshal(logs[0])
	if !strings.Contains(string(raw), `"timestamp":"2026-12-20T10:00:05.001Z"`) {
		t.Errorf("wire log = %s", raw)
	}
}

// ---- listing ---------------------------------------------------------------

// Paging through List visits every job once (no duplicate, none missing),
// newest first, and Total is the count of every match, even when jobs share
// a created_at.
func TestInvariantListPagesPartitionTheJobs(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	want := map[string]bool{}
	for i := 0; i < 37; i++ {
		if i%10 == 0 {
			h.clock.add(time.Second) // ten jobs share each created_at
		}
		want[mustAdd(t, q, "work", nil, SendOptions{DelaySeconds: 60})] = true
	}
	for _, size := range []int{1, 7, 10, 36, 37, 500} {
		seen := map[string]bool{}
		var last time.Time
		for offset := 0; ; offset += size {
			page, err := q.List(h.ctx, ListOptions{Limit: size, Offset: offset})
			if err != nil {
				t.Fatal(err)
			}
			if page.Total != 37 {
				t.Fatalf("size %d offset %d: total %d", size, offset, page.Total)
			}
			if len(page.Jobs) == 0 {
				break
			}
			for _, j := range page.Jobs {
				if seen[j.ID] || !want[j.ID] {
					t.Fatalf("size %d offset %d: job %s seen twice or unknown", size, offset, j.ID)
				}
				if !last.IsZero() && j.CreatedAt.After(last) {
					t.Fatalf("size %d offset %d: not newest first", size, offset)
				}
				seen[j.ID], last = true, j.CreatedAt
			}
		}
		if len(seen) != 37 {
			t.Fatalf("size %d: saw %d of 37", size, len(seen))
		}
	}
	stats, _ := q.Stats(h.ctx)
	if stats[StateCreated] != 37 || len(stats) != 5 {
		t.Fatalf("stats = %v", stats)
	}
}

// List's search is a literal substring: the LIKE wildcards % and _ and the
// escape character match only themselves.
func TestInvariantListSearchEscapesWildcards(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	for _, name := range []string{"a%b", "a_b", "axb", `a\b`, "plain"} {
		mustAdd(t, q, name, nil, SendOptions{DelaySeconds: 60})
	}
	for search, want := range map[string]string{
		"%": "a%b", "_": "a_b", `\`: `a\b`, "a%": "a%b", "a_b": "a_b", "x": "axb", "PLAIN": "plain", "%%": "", "a__": "",
	} {
		res, err := q.List(h.ctx, ListOptions{Search: search})
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, j := range res.Jobs {
			names = append(names, j.Name)
		}
		if got := strings.Join(names, ","); got != want || res.Total != len(names) {
			t.Errorf("search %q = %q (total %d), want %q", search, got, res.Total, want)
		}
	}
}

// ---- the connection pool -------------------------------------------------

// No queue call holds a connection while asking for another: 64 goroutines
// run every read and write against the pool of 8 and all finish.
func TestInvariantNoPoolDeadlockUnder64Goroutines(t *testing.T) {
	h := newHarness(t)
	q := h.queue()
	q.Register("work", func(ctx context.Context, job *Context) error {
		job.Logger.Info("ran")
		return nil
	})
	if _, err := q.Schedule(h.ctx, "work", nil, "* * * * *", "UTC"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 64)
	for g := 0; g < 64; g++ {
		go func() {
			for i := 0; i < 4; i++ {
				id, err := q.Add(h.ctx, "work", map[string]int{"g": g}, SendOptions{DelaySeconds: (g % 2) * 60})
				if err != nil {
					done <- err
					return
				}
				calls := []func() error{
					func() error { _, err := q.Get(h.ctx, id); return err },
					func() error { _, err := q.List(h.ctx, ListOptions{Search: "wor", Limit: 5}); return err },
					func() error { _, err := q.Stats(h.ctx); return err },
					func() error { _, err := q.Available(h.ctx); return err },
					func() error { _, err := q.Schedules(h.ctx); return err },
					func() error { _, err := q.Logs(h.ctx, id, 0, 0); return err },
					func() error { _, err := q.Tick(h.ctx, TickOptions{}); return err },
					func() error { q.RerunMany(h.ctx, []string{id}); return nil },
					func() error {
						if err := q.Cancel(h.ctx, id); err != nil && apiCode(err) != "JOB_ACTION_NOT_ALLOWED" {
							return err
						}
						return nil
					},
					func() error { return q.Delete(h.ctx, id) },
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
	q.Idle()
}

// ---- cron ------------------------------------------------------------------

// invField is one generated cron field: its text and the values it means,
// worked out from the syntax's definition, not by ParseCron.
type invField struct {
	text       string
	set        map[int]bool
	restricted bool
}

func invGenField(rng *rand.Rand, lo, hi int) invField {
	f := invField{set: map[int]bool{}, restricted: true}
	a := lo + rng.IntN(hi-lo+1)
	b := a + rng.IntN(hi-a+1)
	step := 1 + rng.IntN(7)
	switch rng.IntN(7) {
	case 0:
		f.text, f.restricted = "*", false
		for v := lo; v <= hi; v++ {
			f.set[v] = true
		}
	case 1:
		f.text = strconv.Itoa(a)
		f.set[a] = true
	case 2:
		f.text = fmt.Sprintf("%d-%d", a, b)
		for v := a; v <= b; v++ {
			f.set[v] = true
		}
	case 3:
		f.text = fmt.Sprintf("*/%d", step)
		for v := lo; v <= hi; v += step {
			f.set[v] = true
		}
	case 4:
		f.text = fmt.Sprintf("%d-%d/%d", a, b, step)
		for v := a; v <= b; v += step {
			f.set[v] = true
		}
	case 5:
		f.text = fmt.Sprintf("%d/%d", a, step)
		for v := a; v <= hi; v += step {
			f.set[v] = true
		}
	default:
		parts := []string{}
		for i := 0; i < 1+rng.IntN(4); i++ {
			v := lo + rng.IntN(hi-lo+1)
			parts = append(parts, strconv.Itoa(v))
			f.set[v] = true
		}
		f.text = strings.Join(parts, ",")
	}
	return f
}

// PROPERTY (seeded, 400 expressions × 3 start times, UTC): Next is the
// earliest matching time strictly after its argument, checked against a
// brute-force search that knows each field as a plain set of values.
func TestInvariantCronNextMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 12))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 400; i++ {
		minute, hour := invGenField(rng, 0, 59), invGenField(rng, 0, 23)
		dom, mon, dow := invGenField(rng, 1, 31), invGenField(rng, 1, 12), invGenField(rng, 0, 7)
		if dow.set[7] { // 0 or 7 is Sunday
			dow.set[0] = true
		}
		expr := strings.Join([]string{minute.text, hour.text, dom.text, mon.text, dow.text}, " ")
		c, err := ParseCron(expr)
		if err != nil {
			t.Fatalf("ParseCron(%q): %v", expr, err)
		}
		if c.String() != expr {
			t.Fatalf("String() = %q, want %q", c.String(), expr)
		}
		dayOK := func(d time.Time) bool {
			if !mon.set[int(d.Month())] {
				return false
			}
			domOK, dowOK := dom.set[d.Day()], dow.set[int(d.Weekday())]
			switch {
			case dom.restricted && dow.restricted:
				return domOK || dowOK
			case dom.restricted:
				return domOK
			case dow.restricted:
				return dowOK
			}
			return true
		}
		brute := func(from time.Time) (time.Time, bool) {
			first := from.Truncate(time.Minute).Add(time.Minute)
			day := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
			for n := 0; n < 366*9; n, day = n+1, day.AddDate(0, 0, 1) {
				if !dayOK(day) {
					continue
				}
				for h := 0; h < 24; h++ {
					for m := 0; m < 60 && hour.set[h]; m++ {
						at := day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
						if minute.set[m] && !at.Before(first) {
							return at, true
						}
					}
				}
			}
			return time.Time{}, false
		}
		for j := 0; j < 3; j++ {
			from := base.Add(time.Duration(rng.Int64N(int64(3 * 366 * 24 * time.Hour)))).Truncate(time.Millisecond)
			got, ok := c.Next(from)
			want, wantOK := brute(from)
			if !wantOK {
				// Nothing in nine years (a leap day falls in any nine): never.
				if ok {
					t.Fatalf("%q from %s = %s, brute force finds nothing in nine years", expr, from, got)
				}
				continue
			}
			if !ok || !got.Equal(want) {
				t.Fatalf("%q from %s = %s (ok %v), brute force says %s", expr, from.Format(time.RFC3339Nano), got, ok, want)
			}
			if !got.After(from) {
				t.Fatalf("%q from %s = %s: not strictly after", expr, from, got)
			}
		}
	}
}

// Month ends, leap days, the last day and sub-second arguments, as literals.
func TestInvariantCronCalendarEdges(t *testing.T) {
	cases := []struct{ cron, tz, from, want string }{
		{"0 0 29 2 *", "UTC", "2026-01-01T00:00:00Z", "2028-02-29T00:00:00Z"},            // the next leap day
		{"0 0 29 2 *", "UTC", "2096-03-01T00:00:00Z", "2104-02-29T00:00:00Z"},            // 2100 is not a leap year
		{"0 0 L 2 *", "UTC", "2028-02-01T00:00:00Z", "2028-02-29T00:00:00Z"},             // L in a leap February
		{"0 0 L * *", "UTC", "2026-04-30T00:00:00Z", "2026-05-31T00:00:00Z"},             // strictly after
		{"0 0 31 * *", "UTC", "2026-01-31T00:00:00Z", "2026-03-31T00:00:00Z"},            // February has no 31st
		{"59 23 31 12 *", "UTC", "2026-12-31T23:59:00Z", "2027-12-31T23:59:00Z"},         // the year rolls over
		{"0 0 1 1 *", "UTC", "2026-12-31T23:59:59.999Z", "2027-01-01T00:00:00Z"},         // a millisecond before
		{"* * * * * *", "UTC", "2026-01-01T00:00:00.500Z", "2026-01-01T00:00:01Z"},       // sub-second argument
		{"* * * * * *", "UTC", "2026-01-01T00:00:00Z", "2026-01-01T00:00:01Z"},           // never its own argument
		{"0 0 * * 5#5", "UTC", "2026-01-31T00:00:00Z", "2026-05-29T00:00:00Z"},           // the next month with five Fridays
		{"0 0 * * 0L", "UTC", "2026-02-01T00:00:00Z", "2026-02-22T00:00:00Z"},            // the last Sunday
		{"0 0 * * SUN", "UTC", "2026-01-01T00:00:00Z", "2026-01-04T00:00:00Z"},           // names
		{"0 0 * * sun", "UTC", "2026-01-01T00:00:00Z", "2026-01-04T00:00:00Z"},           // any case
		{"0 0 1 jan ?", "UTC", "2026-03-01T00:00:00Z", "2027-01-01T00:00:00Z"},           // ? is *
		{"@DAILY", "UTC", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"},                // aliases, any case
		{"  0 0 * * *  ", "UTC", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"},         // surrounding space
		{"0 12 * * *", "Asia/Kathmandu", "2026-01-01T00:00:00Z", "2026-01-01T06:15:00Z"}, // a :45 zone
		// New York falls back on 2026-11-01: 01:30 happens twice, a daily job fires once.
		{"30 1 * * *", "America/New_York", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z"},
		// New York springs forward on 2026-03-08: noon that day is 16:00 UTC.
		{"0 12 * * *", "America/New_York", "2026-03-07T17:00:00Z", "2026-03-08T16:00:00Z"},
	}
	for _, c := range cases {
		from, err := time.Parse(time.RFC3339Nano, c.from)
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := NextCronRun(c.cron, from, c.tz)
		if err != nil || !ok || got.UTC().Format(time.RFC3339Nano) != c.want {
			t.Errorf("%q (%s) from %s = %s ok=%v err=%v, want %s", c.cron, c.tz, c.from, got.UTC().Format(time.RFC3339Nano), ok, err, c.want)
		}
	}
}

// PROPERTY: following Next from its own result gives strictly increasing
// times, in every zone, across both daylight-saving changes of a year.
func TestInvariantCronNextChainIsStrictlyIncreasing(t *testing.T) {
	for _, tz := range []string{"UTC", "America/New_York", "Europe/London", "Australia/Lord_Howe", "Asia/Kolkata", "Pacific/Apia"} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		for _, expr := range []string{"*/20 * * * *", "30 1,2,3 * * *", "0 0 * * *", "15 2 L * *", "0 */6 * * 1#1"} {
			c, err := ParseCron(expr)
			if err != nil {
				t.Fatal(err)
			}
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)
			for i := 0; i < 400; i++ {
				next, ok := c.Next(at)
				if !ok || !next.After(at) || next.Nanosecond() != 0 || next.Location() != loc {
					t.Fatalf("%q in %s: Next(%s) = %s ok=%v", expr, tz, at, next, ok)
				}
				at = next
			}
		}
	}
}

// Fixed; this did not hold: ParseCron never panics. A step so large that adding it
// overflows int makes the field loop shift by a negative count: a panic
// (runtime error: negative shift amount) reachable from
// POST /jobs/schedule {"cron": "1/9223372036854775807 * * * *"}.
func TestFixed_CronStepOverflowPanics(t *testing.T) {
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("ParseCron panicked: %v", v)
		}
	}()
	c, err := ParseCron("1/9223372036854775807 * * * *")
	if err != nil {
		return // refusing it is fine
	}
	// Accepting it is fine too: then it means minute 1.
	next, ok := c.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if !ok || next.UTC().Format(time.RFC3339) != "2026-01-01T00:01:00Z" {
		t.Fatalf("Next = %s ok=%v", next, ok)
	}
}

// Fixed; this did not hold: Next returns the first matching time after its argument
// (its own doc comment). When clocks fall back the hour 01:00–01:59 happens
// twice, and Next skips the second one: an hourly schedule in New York
// goes from 01:00 EDT (05:00Z) straight to 02:00 EST (07:00Z), two hours
// apart, passing over 01:00 EST (06:00Z), which matches "0 * * * *".
func TestFixed_CronSkipsTheRepeatedHourWhenClocksFallBack(t *testing.T) {
	from := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC)
	got, ok, err := NextCronRun("0 * * * *", from, "America/New_York")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if want := "2026-11-01T06:00:00Z"; got.UTC().Format(time.RFC3339) != want {
		t.Fatalf("Next(0 * * * *) after 01:00 EDT = %s (%s), want %s (01:00 EST)", got.UTC().Format(time.RFC3339), got, want)
	}
}

// invCronZones are the zones FuzzCron picks from.
var invCronZones = []string{"UTC", "America/New_York", "Europe/London", "Australia/Lord_Howe", "Asia/Kathmandu", "Pacific/Apia", "America/Sao_Paulo"}

// PROPERTY (fuzz): ParseCron never panics; an accepted expression prints
// as it was given; Next is strictly after its argument, on a whole second,
// within the 30-year horizon, and stable (asking again from one second
// before the answer gives the same answer).
func FuzzCron(f *testing.F) {
	for _, seed := range []string{
		"* * * * *", "*/15 * * * *", "0 9 * * MON-FRI", "0 0 L * *", "0 0 * * 5#2", "0 0 * * 5L", "0 0 13 * 5",
		"30 * * * * *", "@hourly", "@weekly", "0 0 30 2 *", "10-20/5 8 * * *", "0 0 1,L * *", "0 0 * * 7", "0 0 * * 0-7",
		"? ? ? ? ?", "0 0 * * 1/2", "0 0 */2 * */2", "59 59 23 31 12 6", "0 0 L * 0L", "0 0 * * sun#5,MON#1",
		"1/9223372036854775807 * * * *", "* * * * 1#", "* * * * L", "* * , * *", "*/ * * * *", "- * * * *", "0-0-0 * * * *",
		"\x00 * * * *", "* * * * * * *", "", "@", "0 0 L-1 * *", "0 0 * * #1", "0 0 * * 8L", "00 00 01 01 00",
	} {
		f.Add(seed, int64(1767225600), uint8(0))
		f.Add(seed, int64(1793509200), uint8(1)) // 2026-11-01T05:00Z: New York falls back
	}
	f.Fuzz(func(t *testing.T, expr string, unix int64, zone uint8) {
		var c *Cron
		var err error
		func() {
			defer func() {
				if v := recover(); v != nil {
					t.Fatalf("ParseCron(%q) panicked: %v", expr, v)
				}
			}()
			c, err = ParseCron(expr)
		}()
		if err != nil {
			if c != nil {
				t.Fatalf("ParseCron(%q) returned a Cron with error %v", expr, err)
			}
			return
		}
		if c.String() != expr {
			t.Fatalf("String() = %q, want %q", c.String(), expr)
		}
		loc, lerr := time.LoadLocation(invCronZones[int(zone)%len(invCronZones)])
		if lerr != nil {
			t.Skip(lerr)
		}
		// 1970..2200: the tz database's rules are defined there.
		unix %= 7_258_118_400
		if unix < 0 {
			unix = -unix
		}
		from := time.Unix(unix, 123_000_000).In(loc)
		next, ok := c.Next(from)
		if !ok {
			return
		}
		if !next.After(from) || next.Nanosecond() != 0 || next.Location() != loc || next.After(from.AddDate(30, 0, 0)) {
			t.Fatalf("%q: Next(%s) = %s", expr, from, next)
		}
		again, ok := c.Next(next.Add(-time.Second))
		if !ok || !again.Equal(next) {
			t.Fatalf("%q: Next(%s) = %s but Next(one second before it) = %s ok=%v", expr, from, next, again, ok)
		}
	})
}

// ---- the routes --------------------------------------------------------------

// Validation errors have groot's {field: [messages]} shape, with one entry
// per bad field, and a refused request writes nothing.
func TestInvariantRouteValidationShape(t *testing.T) {
	r := newRoutes(t)
	got := r.do(t, "POST", "/api/v1/jobs", `{"jobName":"","options":{"retryLimit":101,"priority":1.5,"delaySeconds":"x","singletonKey":""}}`)
	want := map[string][]string{
		"jobName":              {"Too small: expected string to have >=1 characters"},
		"options.delaySeconds": {"Invalid input: expected number, received NaN"},
		"options.priority":     {"Invalid input: expected int, received number"},
		"options.retryLimit":   {"Too big: expected number to be <=100"},
		"options.singletonKey": {"Too small: expected string to have >=1 characters"},
	}
	if got.status != http.StatusBadRequest || got.body.Error.Code != "VALIDATION_ERROR" || got.body.Error.Message != "Validation failed" ||
		!reflect.DeepEqual(details(got), want) {
		t.Fatalf("status %d error %+v details %s", got.status, got.body.Error, got.body.Error.Details)
	}
	var rows int
	r.db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("a refused request wrote %d rows", rows)
	}
}
