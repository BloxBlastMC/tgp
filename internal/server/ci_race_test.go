package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/storage"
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
	// Deleting the repository cascades through its CI rows.
	took("deleting the repository", func() { p.admin.mustDo("DELETE", "/repos/game", nil, 204) })
}

// Two re-runs that both read finished attempt 1 used to both write attempt
// 2, each inserting a set of jobs. The attempt is claimed conditionally:
// the second gets a conflict and inserts nothing.
func TestCIRerunClaimsTheAttempt(t *testing.T) {
	p := newPREnv(t)
	p.commit("main", ".tgp/workflows/ci.yml", quickWF, "CI")
	rn := p.registerRunner(p.admin, "r1", 4)
	rn.complete(rn.mustFetch().ID, "failure", nil)
	if r := p.run(1); runState(r) != "completed/failure" {
		t.Fatalf("setup: %s", runState(r))
	}
	ctx := t.Context()
	// Both requests read the run before either re-runs it.
	first, second := p.dbRun(1), p.dbRun(1)
	rerun := func(run *model.WorkflowRun) error {
		return p.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return p.srv.rerunRun(ctx, tx, run, false, nil)
		})
	}
	if err := rerun(first); err != nil {
		t.Fatal(err)
	}
	if err := rerun(second); !errors.Is(err, errRerunRace) {
		t.Fatalf("second re-run of attempt 1: %v, want errRerunRace", err)
	}
	if r := p.dbRun(1); r.Attempt != 2 || r.Status != model.RunQueued {
		t.Fatalf("run: attempt %d %s", r.Attempt, r.Status)
	}
	n, err := p.db.NewSelect().Model((*model.Job)(nil)).Where("run_id = ? AND attempt = 2", first.ID).Count(ctx)
	if err != nil || n != 1 {
		t.Fatalf("attempt 2 has %d jobs (%v), want 1", n, err)
	}
	// Through the API, a re-run of a run that is running again conflicts.
	p.tom.mustDo("POST", "/repos/game/runs/1/rerun", nil, 409)
	// A job of an older attempt can't be re-run.
	rn.complete(rn.mustFetch().ID, "failure", nil)
	old := p.dbJobs(first.ID, 1)["test"]
	if res := p.tom.do("POST", fmt.Sprintf("/repos/game/jobs/%d/rerun", old.ID), nil); res.status != 409 {
		t.Fatalf("re-run of an old attempt's job: %d %s", res.status, res.body)
	}
	stale := p.dbRun(1)
	stale.Attempt = 1
	if err := rerun(stale); !errors.Is(err, errRerunRace) {
		t.Fatalf("re-run from a stale attempt: %v", err)
	}
}

// Two uploads with different names both found room for themselves in the
// repository's artifact quota and both were recorded, together exceeding
// it. The quota is checked again when an upload is recorded.
func TestCIArtifactQuotaConcurrentUploads(t *testing.T) {
	p := newPREnv(t)
	p.commit("main", ".tgp/workflows/ci.yml", quickWF, "CI")
	rn := p.registerRunner(p.admin, "r1", 4)
	job := rn.mustFetch()
	p.setCI(map[string]any{"artifact_max_mb": 1, "artifact_quota_mb": 1})
	art := func(name string, size int) resp {
		return rn.send("PUT", fmt.Sprintf("/jobs/%d/artifacts?name=%s&overwrite=1", job.ID, name), bytes.Repeat([]byte("z"), size))
	}
	// 400 KiB used; two 500 KiB uploads each fit alone, not together.
	if r := art("base", 400<<10); r.status != 201 {
		t.Fatalf("base: %d %s", r.status, r.body)
	}
	// The second upload happens while the first is between storing its
	// blob and recording it.
	var fired atomic.Bool
	var second resp
	p.srv.ci.artifactStaged = func() {
		if fired.CompareAndSwap(false, true) {
			second = art("two", 500<<10)
		}
	}
	first := art("one", 500<<10)
	p.srv.ci.artifactStaged = nil
	if second.status != 201 {
		t.Fatalf("second upload: %d %s", second.status, second.body)
	}
	if first.status != 422 || first.code() != "validation_failed" {
		t.Fatalf("first upload, over the quota once the second was recorded: %d %s", first.status, first.body)
	}
	var used int64
	if err := p.db.NewSelect().Model((*model.Artifact)(nil)).ColumnExpr("COALESCE(SUM(size), 0)").Scan(t.Context(), &used); err != nil {
		t.Fatal(err)
	}
	if used != 900<<10 {
		t.Fatalf("recorded %d bytes of artifacts, want %d", used, 900<<10)
	}
	// The rejected upload's blob is gone: only base's and two's remain.
	local, ok := p.srv.store.(*storage.Local)
	if !ok {
		t.Fatalf("store is %T", p.srv.store)
	}
	blobs := 0
	if err := filepath.WalkDir(filepath.Join(local.Root, "artifacts"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			blobs++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if blobs != 2 {
		t.Fatalf("%d artifact blobs stored, want 2", blobs)
	}
	// Replacing an artifact counts only the difference: 400 KiB base
	// becomes 500 KiB (1000 KiB in all), which fits.
	if r := art("base", 500<<10); r.status != 201 {
		t.Fatalf("replace base: %d %s", r.status, r.body)
	}
	if r := art("three", 100<<10); r.status != 422 && r.status != 413 {
		t.Fatalf("over the quota: %d %s", r.status, r.body)
	}
}

// completeJob acts on the job as its caller read it, possibly before the
// lock: the janitor's stale-queue or lost-runner verdict must not kill a
// job that was assigned or handed to another runner since.
func TestCICompleteJobIgnoresStaleView(t *testing.T) {
	p := newPREnv(t)
	p.commit("main", ".tgp/workflows/ci.yml", quickWF, "CI")
	ctx := t.Context()
	load := func(id int64) *model.Job {
		j := new(model.Job)
		if err := p.db.NewSelect().Model(j).Where("id = ?", id).Scan(ctx); err != nil {
			t.Fatal(err)
		}
		return j
	}
	var queued model.Job
	if err := p.db.NewSelect().Model(&queued).Where("status = ?", model.JobQueued).Limit(1).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	staleQueued := queued // the janitor's view: queued for too long

	r1 := p.registerRunner(p.admin, "r1", 1)
	spec := r1.mustFetch()
	if spec.ID != queued.ID {
		t.Fatalf("fetched job %d, want %d", spec.ID, queued.ID)
	}
	complete := func(j *model.Job, conclusion string) {
		t.Helper()
		if err := p.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return p.srv.completeJob(ctx, tx, j, conclusion, "stale verdict", nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	complete(&staleQueued, model.ConclusionCancelled)
	if j := load(spec.ID); j.Status != model.JobInProgress {
		t.Fatalf("a stale queued view cancelled the assigned job: %s %s", j.Status, j.FailureReason)
	}

	// The same job on another runner: r1's stale view mustn't fail it.
	staleR1 := load(spec.ID)
	r2 := p.registerRunner(p.admin, "r2", 1)
	if _, err := p.db.NewUpdate().Model((*model.Job)(nil)).Set("runner_id = ?", r2.id).Where("id = ?", spec.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	complete(staleR1, model.ConclusionFailure)
	if j := load(spec.ID); j.Status != model.JobInProgress {
		t.Fatalf("r1's stale view failed r2's job: %s %s", j.Status, j.FailureReason)
	}

	// A current view still completes it.
	complete(load(spec.ID), model.ConclusionFailure)
	if j := load(spec.ID); j.Status != model.JobCompleted {
		t.Fatalf("current view: %s", j.Status)
	}
}
