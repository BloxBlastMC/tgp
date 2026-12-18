package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
)

// These tests cover races between CI transitions. SQLite runs one
// transaction at a time, so the interleavings that break on Postgres
// (READ COMMITTED) can't be produced here; the tests check the pieces that
// make them safe there: every transition takes the repository's CI lock,
// conditional claims refuse stale views, the janitor repairs what a lost
// transition would leave, and the artifact quota is rechecked when the
// upload is recorded.

func (p *prEnv) dbRun(n int64) *model.WorkflowRun {
	p.t.Helper()
	r := new(model.WorkflowRun)
	if err := p.db.NewSelect().Model(r).Where("number = ?", n).Scan(context.Background()); err != nil {
		p.t.Fatal(err)
	}
	return r
}

func (p *prEnv) dbJobs(runID int64, attempt int) map[string]*model.Job {
	p.t.Helper()
	var jobs []*model.Job
	if err := p.db.NewSelect().Model(&jobs).Where("run_id = ? AND attempt = ?", runID, attempt).Scan(context.Background()); err != nil {
		p.t.Fatal(err)
	}
	out := map[string]*model.Job{}
	for _, j := range jobs {
		out[j.Key] = j
	}
	return out
}

// lostCompletion records a job's end without advancing its run: what a
// completion that read its run's jobs before another one committed used to
// leave behind.
func (p *prEnv) lostCompletion(jobID int64) {
	p.t.Helper()
	if _, err := p.db.NewUpdate().Model((*model.Job)(nil)).
		Set("status = ?, conclusion = ?, completed_at = ?, token_hash = NULL", model.JobCompleted, model.ConclusionSuccess, time.Now()).
		Where("id = ?", jobID).Exec(context.Background()); err != nil {
		p.t.Fatal(err)
	}
}

// Two runners finishing a run's last two jobs at once each saw the other
// job still running, so neither completed the run nor queued the job that
// needs both. The janitor repairs such runs.
func TestCIJanitorRepairsStuckRun(t *testing.T) {
	p := newPREnv(t)
	wf := "name: CI\non: push\njobs:\n  a: {steps: [{run: a}]}\n  b: {steps: [{run: b}]}\n  c:\n    needs: [a, b]\n    steps: [{run: c}]\n"
	p.commit("main", ".tgp/workflows/ci.yml", wf, "CI")
	rn := p.registerRunner(p.admin, "r1", 4)
	a := rn.mustFetch()
	b := rn.mustFetch(a.ID)
	p.lostCompletion(a.ID)
	p.lostCompletion(b.ID)
	if r := p.run(1); r.Status != "in_progress" {
		t.Fatalf("setup: run %s", runState(r))
	}
	run := p.dbRun(1)
	if j := p.dbJobs(run.ID, 1)["c"]; j.Status != model.JobPending {
		t.Fatalf("setup: c is %s", j.Status)
	}
	ctx := t.Context()
	if err := p.srv.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	if j := p.dbJobs(run.ID, 1)["c"]; j.Status != model.JobQueued {
		t.Fatalf("janitor left c %s", j.Status)
	}
	c := rn.mustFetch()
	if c.JobKey != "c" {
		t.Fatalf("fetched %s", c.JobKey)
	}
	// The same for the run itself: every job finished, the run didn't.
	p.lostCompletion(c.ID)
	if r := p.run(1); r.Status != "in_progress" {
		t.Fatalf("setup: run %s", runState(r))
	}
	if err := p.srv.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	if r := p.run(1); runState(r) != "completed/success" {
		t.Fatalf("janitor left the run %s", runState(r))
	}
	// A healthy run is left alone.
	p.commit("main", "x", "1", "Again")
	if err := p.srv.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	if r := p.run(2); r.Status != "queued" {
		t.Fatalf("healthy run: %s", runState(r))
	}
	jobs := p.dbJobs(p.dbRun(2).ID, 1)
	if jobs["a"].Status != model.JobQueued || jobs["c"].Status != model.JobPending {
		t.Fatalf("healthy run's jobs: a %s c %s", jobs["a"].Status, jobs["c"].Status)
	}
}

// A new run that found its concurrency group busy and waited, while the
// group's active run finished without seeing it, stayed waiting in an idle
// group. The janitor starts it.
func TestCIJanitorReleasesIdleConcurrencyGroup(t *testing.T) {
	p := newPREnv(t)
	wf := "name: Deploy\non: push\nconcurrency: deploy\njobs:\n  deploy:\n    steps: [{run: ./deploy}]\n"
	p.commit("main", ".tgp/workflows/deploy.yml", wf, "Deploy 1")
	rn := p.registerRunner(p.admin, "r1", 4)
	j1 := rn.mustFetch()
	p.commit("main", "a", "1", "Deploy 2")
	if r := p.run(2); r.Status != "waiting" {
		t.Fatalf("setup: run 2 %s", runState(r))
	}
	// Run 1 finishes without releasing the group.
	ctx := t.Context()
	p.lostCompletion(j1.ID)
	if _, err := p.db.NewUpdate().Model((*model.WorkflowRun)(nil)).
		Set("status = ?, conclusion = ?, completed_at = ?", model.RunCompleted, model.ConclusionSuccess, time.Now()).
		Where("id = ?", p.dbRun(1).ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.srv.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	if r := p.run(2); r.Status != "queued" {
		t.Fatalf("janitor left run 2 %s", runState(r))
	}
	if j := rn.mustFetch(); j.RunNumber != 2 {
		t.Fatalf("fetched a job of run %d", j.RunNumber)
	}
	// A waiting run behind an active one stays waiting.
	p.commit("main", "a", "2", "Deploy 3")
	if err := p.srv.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	if r := p.run(3); r.Status != "waiting" {
		t.Fatalf("run 3 behind an active run: %s", runState(r))
	}
}

// Every transition of a run takes its repository's CI lock, which on
// Postgres serialises them (see lockCIRepo): creating (admitting) a run,
// assigning, completing, requeueing and cancelling jobs, re-running, and
// the janitor's repairs.
func TestCITransitionsTakeRepoLock(t *testing.T) {
	p := newPREnv(t)
	var mu sync.Mutex
	locks := 0
	p.srv.ci.lockHook = func(int64) {
		mu.Lock()
		locks++
		mu.Unlock()
	}
	defer func() { p.srv.ci.lockHook = nil }()
	took := func(what string, f func()) {
		t.Helper()
		mu.Lock()
		before := locks
		mu.Unlock()
		f()
		mu.Lock()
		after := locks
		mu.Unlock()
		if after == before {
			t.Fatalf("%s took no repository CI lock", what)
		}
	}
	rn := p.registerRunner(p.admin, "r1", 4)
	clock := time.Now().UTC()
	p.srv.ci.now = func() time.Time { return clock }
	defer func() { p.srv.ci.now = nil }()
	took("creating a run", func() { p.commit("main", ".tgp/workflows/ci.yml", quickWF, "CI") })
	var j1 int64
	took("assigning a job", func() { j1 = rn.mustFetch().ID })
	took("requeueing a lost job", func() {
		clock = clock.Add(time.Minute)
		rn.heartbeat()
	})
	took("assigning it again", func() { j1 = rn.mustFetch().ID })
	took("completing a job", func() { rn.complete(j1, "failure", nil) })
	took("re-running", func() { p.tom.mustDo("POST", "/repos/game/runs/1/rerun", nil, 200) })
	took("cancelling", func() { p.mia.mustDo("POST", "/repos/game/runs/1/cancel", nil, 200) })
	took("re-running again", func() { p.tom.mustDo("POST", "/repos/game/runs/1/rerun", nil, 200) })
	j2 := rn.mustFetch().ID
	took("the janitor failing a silent job", func() {
		clock = clock.Add(time.Hour)
		if err := p.srv.RunCIJanitor(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	var job model.Job
	if err := p.db.NewSelect().Model(&job).Where("id = ?", j2).Scan(t.Context()); err != nil || job.Status != model.JobCompleted {
		t.Fatalf("janitor: %s %v", job.Status, err)
	}
}
