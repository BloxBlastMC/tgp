package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/auth"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/ci/runnerapi"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/ci/scheduler"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/registry"
)

// runnerOnline reports whether a runner has been heard from recently.
func runnerOnline(r *model.Runner, now time.Time, cs ciSettings) bool {
	return r.LastSeenAt != nil && now.Sub(*r.LastSeenAt) < cs.offlineAfter()
}

// toSchedRunner converts a runner; repos is its repository set (see
// runnerRepoSets), used when the runner is restricted.
func toSchedRunner(r *model.Runner, busy int, repos map[int64]bool, now time.Time, cs ciSettings) scheduler.Runner {
	sr := scheduler.Runner{ID: r.ID, Labels: jsonStrings(r.Labels), Capacity: r.Capacity, Busy: busy, Disabled: r.Disabled,
		Online: runnerOnline(r, now, cs), HostMode: r.HostMode, Restricted: r.RestrictRepos, Repos: repos}
	if r.CPUPercent != nil {
		sr.CPUPercent = *r.CPUPercent
	}
	return sr
}

// runnerRepoSets loads the repositories runners are restricted to, by
// runner ID: all runners' when runnerID is 0, else that runner's.
func runnerRepoSets(ctx context.Context, db bun.IDB, runnerID int64) (map[int64]map[int64]bool, error) {
	var rows []model.RunnerRepo
	q := db.NewSelect().Model(&rows)
	if runnerID != 0 {
		q = q.Where("runner_id = ?", runnerID)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	out := map[int64]map[int64]bool{}
	for _, r := range rows {
		if out[r.RunnerID] == nil {
			out[r.RunnerID] = map[int64]bool{}
		}
		out[r.RunnerID][r.RepoID] = true
	}
	return out, nil
}

// schedState snapshots the running jobs.
func (s *Server) schedState(ctx context.Context, db bun.IDB) (scheduler.State, map[int64]int, error) {
	var running []struct {
		RepoID   int64      `bun:"repo_id"`
		RunID    int64      `bun:"run_id"`
		Key      string     `bun:"key"`
		RunnerID *int64     `bun:"runner_id"`
		Started  *time.Time `bun:"started_at"`
		Host     bool       `bun:"host"`
	}
	if err := db.NewSelect().Model((*model.Job)(nil)).Column("repo_id", "run_id", "key", "runner_id", "started_at", "host").
		Where("status = ?", model.JobInProgress).Scan(ctx, &running); err != nil {
		return scheduler.State{}, nil, err
	}
	st := scheduler.State{RepoRunning: map[int64]int{}, RepoLastRun: map[int64]time.Time{}, GroupRunning: map[string]int{}, HostBusy: map[int64]bool{}}
	perRunner := map[int64]int{}
	for _, r := range running {
		st.Running++
		st.RepoRunning[r.RepoID]++
		st.GroupRunning[groupKey(r.RunID, r.Key)]++
		if r.RunnerID != nil {
			perRunner[*r.RunnerID]++
			if r.Host {
				st.HostBusy[*r.RunnerID] = true
			}
		}
	}
	var last []struct {
		RepoID int64     `bun:"repo_id"`
		At     time.Time `bun:"at"`
	}
	if err := db.NewSelect().Model((*model.Job)(nil)).ColumnExpr("repo_id, MAX(started_at) AS at").
		Where("started_at > ?", s.now().Add(-24*time.Hour)).Group("repo_id").Scan(ctx, &last); err != nil {
		return st, perRunner, err
	}
	for _, l := range last {
		st.RepoLastRun[l.RepoID] = l.At
	}
	return st, perRunner, nil
}

func schedJob(j *model.Job) scheduler.Job {
	sj := scheduler.Job{ID: j.ID, RepoID: j.RepoID, Labels: jsonStrings(j.Labels), Group: groupKey(j.RunID, j.Key), GroupMax: j.MaxParallel,
		Host: j.Host, Trusted: j.Trusted}
	if j.QueuedAt != nil {
		sj.QueuedAt = *j.QueuedAt
	}
	return sj
}

func groupKey(runID int64, key string) string { return strconv.FormatInt(runID, 10) + "/" + key }

// queuedJobs lists queued jobs for the scheduler, oldest first.
func queuedJobs(ctx context.Context, db bun.IDB) ([]scheduler.Job, error) {
	var rows []model.Job
	if err := db.NewSelect().Model(&rows).Column("id", "repo_id", "run_id", "key", "labels", "queued_at", "max_parallel", "host", "trusted").
		Where("status = ?", model.JobQueued).Order("queued_at", "id").Limit(2000).Scan(ctx); err != nil {
		return nil, err
	}
	out := make([]scheduler.Job, len(rows))
	for i := range rows {
		out[i] = schedJob(&rows[i])
	}
	return out, nil
}

// lockAssignment serialises job assignment across server nodes (on
// Postgres) so the limits hold; callers also hold s.ci.assignMu. It comes
// before any repository CI lock (see lockCIRepo).
func (s *Server) lockAssignment(ctx context.Context, tx bun.Tx) error {
	if !s.db.IsPostgres() {
		return nil
	}
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(7420001)")
	return err
}

// assignJob picks a job for the runner and marks it started, atomically.
func (s *Server) assignJob(ctx context.Context, rn *model.Runner) (*runnerapi.JobSpec, error) {
	cs, err := s.ciSettings(ctx)
	if err != nil {
		return nil, err
	}
	s.ci.assignMu.Lock()
	defer s.ci.assignMu.Unlock()
	var spec *runnerapi.JobSpec
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := s.lockAssignment(ctx, tx); err != nil {
			return err
		}
		st, perRunner, err := s.schedState(ctx, tx)
		if err != nil {
			return err
		}
		queue, err := queuedJobs(ctx, tx)
		if err != nil || len(queue) == 0 {
			return err
		}
		// Use the admin settings as stored now, not as loaded when the
		// fetch began: a fetch long-polls, and a runner restricted (or
		// disabled) meanwhile must not get a job it no longer may run.
		cur := *rn
		if err := tx.NewSelect().Model(&cur).Column("disabled", "restrict_repos").WherePK().Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil // removed meanwhile
			}
			return err
		}
		repos, err := runnerRepoSets(ctx, tx, rn.ID)
		if err != nil {
			return err
		}
		now := s.now()
		pick, ok := scheduler.Pick(cs.limits(), toSchedRunner(&cur, perRunner[rn.ID], repos[rn.ID], now, cs), st, queue)
		if !ok {
			return nil
		}
		// Starting the job is a transition of its run: take the run's
		// repository lock before touching the job row (see lockCIRepo), so
		// a cancellation in progress finishes first and the job, then no
		// longer queued, isn't handed out.
		if err := s.lockCIRepo(ctx, tx, pick.RepoID); err != nil {
			return err
		}
		token := runnerapi.JobTokenPrefix + auth.RandomToken(24)
		hash := auth.HashToken(token)
		res, err := tx.NewUpdate().Model((*model.Job)(nil)).
			Set("status = ?, runner_id = ?, started_at = ?, heartbeat_at = ?, token_hash = ?", model.JobInProgress, rn.ID, now, now, hash).
			Where("id = ? AND status = ?", pick.ID, model.JobQueued).Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // taken concurrently; the runner asks again
		}
		j := new(model.Job)
		if err := tx.NewSelect().Model(j).Where("id = ?", pick.ID).Scan(ctx); err != nil {
			return err
		}
		if _, err := tx.NewUpdate().Model((*model.WorkflowRun)(nil)).
			Set("status = ?, started_at = COALESCE(started_at, ?), updated_at = ?", model.RunInProgress, now, now).
			Where("id = ? AND status = ?", j.RunID, model.RunQueued).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewUpdate().Model((*model.JobStep)(nil)).Set("status = ?, started_at = ?", model.JobInProgress, now).
			Where("job_id = ? AND number = 0", j.ID).Exec(ctx); err != nil {
			return err
		}
		spec, err = s.jobSpec(ctx, tx, j, token, cs)
		return err
	})
	if spec != nil {
		s.ci.logs.notify()
	}
	return spec, err
}

// jobSpec builds what the runner needs to run j.
func (s *Server) jobSpec(ctx context.Context, tx bun.IDB, j *model.Job, token string, cs ciSettings) (*runnerapi.JobSpec, error) {
	run, err := loadRunByID(ctx, tx, j.RunID)
	if err != nil {
		return nil, err
	}
	repo := new(model.Repo)
	if err := tx.NewSelect().Model(repo).Where("id = ?", j.RepoID).Scan(ctx); err != nil {
		return nil, err
	}
	d := parseDef(j)
	jobs, err := runJobs(ctx, tx, run)
	if err != nil {
		return nil, err
	}
	defs := map[int64]jobDef{}
	byKey := map[string][]*model.Job{}
	for _, o := range jobs {
		defs[o.ID] = parseDef(o)
		byKey[o.Key] = append(byKey[o.Key], o)
	}
	needs := map[string]any{}
	for _, n := range jsonStrings(j.Needs) {
		result, outputs := needResult(byKey[n], defs)
		needs[n] = map[string]any{"result": result, "outputs": outputs}
	}
	gh := jsonMap(run.GitHubContext)
	if gh == nil {
		gh = map[string]any{}
	}
	gh["job"] = j.Key
	matrix := jsonMap(j.Matrix)
	if matrix == nil {
		matrix = map[string]any{}
	}
	inputs := map[string]any{}
	for k, v := range jsonStringMap(run.Inputs) {
		inputs[k] = v
	}
	secrets, err := s.jobSecrets(ctx, tx, repo.ID, d.Secrets)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"CI": "true", "TGP_ACTIONS": "true", "GITHUB_ACTIONS": "true"}
	str := func(k string) string {
		switch v := gh[k].(type) {
		case string:
			return v
		case float64:
			return strconv.FormatInt(int64(v), 10)
		}
		return ""
	}
	for name, key := range map[string]string{
		"SHA": "sha", "REF": "ref", "REF_NAME": "ref_name", "REF_TYPE": "ref_type", "REPOSITORY": "repository",
		"REPOSITORY_OWNER": "repository_owner", "RUN_ID": "run_id", "RUN_NUMBER": "run_number", "RUN_ATTEMPT": "run_attempt",
		"ACTOR": "actor", "TRIGGERING_ACTOR": "triggering_actor", "EVENT_NAME": "event_name", "HEAD_REF": "head_ref",
		"BASE_REF": "base_ref", "SERVER_URL": "server_url", "API_URL": "api_url", "WORKFLOW": "workflow", "JOB": "job",
	} {
		env["GITHUB_"+name] = str(key)
		env["TGP_"+name] = str(key)
	}
	// tgp commands in the job use TGP_TOKEN only for TGP_HOST.
	if u := str("server_url"); u != "" {
		env["TGP_HOST"] = u
	}
	spec := &runnerapi.JobSpec{
		ID: j.ID, RunID: run.ID, RunNumber: run.Number, Attempt: run.Attempt, Repo: repo.Name, Workflow: run.WorkflowName,
		JobKey: j.Key, Name: j.Name, Image: j.Image, Host: j.Host, Trusted: j.Trusted,
		ContainerEnv: d.ContainerEnv, Services: d.Services, Steps: d.Steps,
		WorkflowEnv: d.WorkflowEnv, JobEnv: d.JobEnv, Defaults: d.Defaults, Outputs: d.Outputs,
		TimeoutSeconds: j.TimeoutMinutes * 60,
		Resources:      runnerapi.Resources{CPUs: j.CPUs, MemoryBytes: j.MemoryBytes, Pids: j.Pids},
		Contexts: map[string]any{
			"github": gh, "tgp": gh, "matrix": matrix, "needs": needs, "inputs": inputs,
			"strategy": d.Strategy, "vars": map[string]any{},
		},
		Secrets:     secrets,
		Env:         env,
		Git:         runnerapi.GitSource{URL: "/" + repo.Name + ".git", Username: runnerapi.JobTokenUser, Token: token, Ref: run.Ref, SHA: run.HeadSHA},
		MaxLogBytes: int64(cs.MaxLogMB) << 20,
		Registry:    runnerapi.Registry{Host: registryHost(str("server_url")), Path: imagePath(str("repository_owner"), repo.Name)},
	}
	return spec, nil
}

// waitReason explains why a queued job hasn't started.
func (s *Server) waitReasons(ctx context.Context, jobs []*model.Job) (map[int64]string, error) {
	out := map[int64]string{}
	var queued []*model.Job
	for _, j := range jobs {
		if j.Status == model.JobQueued {
			queued = append(queued, j)
		}
	}
	if len(queued) == 0 {
		return out, nil
	}
	cs, err := s.ciSettings(ctx)
	if err != nil {
		return nil, err
	}
	st, perRunner, err := s.schedState(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var rows []*model.Runner
	if err := s.db.NewSelect().Model(&rows).Scan(ctx); err != nil {
		return nil, err
	}
	repos, err := runnerRepoSets(ctx, s.db, 0)
	if err != nil {
		return nil, err
	}
	now := s.now()
	runners := make([]scheduler.Runner, len(rows))
	for i, r := range rows {
		runners[i] = toSchedRunner(r, perRunner[r.ID], repos[r.ID], now, cs)
	}
	for _, j := range queued {
		out[j.ID] = scheduler.WaitReason(cs.limits(), runners, st, schedJob(j))
	}
	return out, nil
}

// ---- janitor ----

// queueTimeout fails jobs that no runner picked up in time.
const queueTimeout = 24 * time.Hour

// cancelGrace is how long a runner has to stop a cancelled job before the
// server marks it cancelled anyway.
const cancelGrace = 2 * time.Minute

// ciJanitor enforces time limits the runners can't: lost runners, jobs
// past their timeout, runners that ignore cancellation, stale queues, log
// and storage retention, and deletes stored blobs once due (purgeBlobs).
// It's idempotent and safe to run on every server node.
func (s *Server) ciJanitor(ctx context.Context) error {
	cs, err := s.ciSettings(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	var running []*model.Job
	if err := s.db.NewSelect().Model(&running).Where("status = ?", model.JobInProgress).Scan(ctx); err != nil {
		return err
	}
	changed := false
	for _, j := range running {
		var conclusion, reason string
		switch {
		case j.HeartbeatAt == nil || now.Sub(*j.HeartbeatAt) > cs.offlineAfter():
			conclusion, reason = model.ConclusionFailure, fmt.Sprintf("The runner stopped responding for over %d seconds (it crashed, lost its connection or was removed)", int(cs.offlineAfter().Seconds()))
		case j.StartedAt != nil && now.Sub(*j.StartedAt) > time.Duration(j.TimeoutMinutes)*time.Minute+cancelGrace:
			conclusion, reason = model.ConclusionTimedOut, fmt.Sprintf("The job exceeded its %d minute timeout", j.TimeoutMinutes)
		case j.StartedAt != nil && now.Sub(*j.StartedAt) > time.Duration(j.TimeoutMinutes)*time.Minute && !j.CancelRequested:
			// Ask the runner to stop; it reports timed_out itself.
			j.CancelRequested, j.CancelledAt = true, &now
			j.FailureReason = fmt.Sprintf("The job exceeded its %d minute timeout", j.TimeoutMinutes)
			// Only if it's still this execution: not finished, requeued or
			// reassigned since it was read.
			q := s.db.NewUpdate().Model(j).Column("cancel_requested", "cancelled_at", "failure_reason").WherePK().
				Where("status = ? AND NOT cancel_requested", model.JobInProgress)
			if j.RunnerID != nil {
				q = q.Where("runner_id = ?", *j.RunnerID)
			}
			if _, err := q.Exec(ctx); err != nil {
				return err
			}
			continue
		case j.CancelRequested && j.CancelledAt != nil && now.Sub(*j.CancelledAt) > cancelGrace:
			conclusion, reason = model.ConclusionCancelled, j.FailureReason
		default:
			continue
		}
		job := j
		if err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return s.completeJob(ctx, tx, job, conclusion, reason, nil)
		}); err != nil {
			return err
		}
		changed = true
	}
	// Jobs nobody picked up.
	var stale []*model.Job
	if err := s.db.NewSelect().Model(&stale).Where("status = ? AND queued_at < ?", model.JobQueued, now.Add(-queueTimeout)).Limit(500).Scan(ctx); err != nil {
		return err
	}
	for _, j := range stale {
		job := j
		if err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return s.completeJob(ctx, tx, job, model.ConclusionCancelled, "No runner picked up the job within 24 hours", nil)
		}); err != nil {
			return err
		}
		changed = true
	}
	if n, err := s.reconcileRuns(ctx); err != nil {
		return fmt.Errorf("reconcile runs: %w", err)
	} else if n > 0 {
		changed = true
	}
	if changed {
		s.ci.wake.notify()
		s.ci.logs.notify()
	}
	if cs.LogRetentionDays > 0 {
		if err := s.expireLogs(ctx, now.Add(-time.Duration(cs.LogRetentionDays)*24*time.Hour)); err != nil {
			return err
		}
	}
	if _, err := s.db.NewDelete().Model((*model.RunnerToken)(nil)).Where("expires_at < ? AND used_at IS NULL", now.Add(-24*time.Hour)).Exec(ctx); err != nil {
		return err
	}
	// Storage retention: blobs due for deletion, expired artifacts,
	// unused caches, cache quotas. Blob deletes may be slow (S3), so this
	// runs at most once a minute.
	if last := s.ci.lastRetention.Load(); last != 0 && now.Sub(time.Unix(0, last)) < time.Minute {
		return nil
	}
	s.ci.lastRetention.Store(now.UnixNano())
	if _, err := s.purgeBlobs(ctx); err != nil {
		return fmt.Errorf("blob deletions: %w", err)
	}
	if err := s.expireArtifacts(ctx); err != nil {
		return fmt.Errorf("artifact retention: %w", err)
	}
	if err := s.expireCaches(ctx, cs); err != nil {
		return fmt.Errorf("cache retention: %w", err)
	}
	if err := s.expireDeliveries(ctx); err != nil {
		return fmt.Errorf("webhook delivery retention: %w", err)
	}
	if err := s.registryGC(ctx); err != nil {
		return fmt.Errorf("registry retention: %w", err)
	}
	return nil
}

// reconcileRuns repairs runs a lost transition left stuck (the state
// machine serialises transitions, but a database from before that, or a
// bug, may hold such runs): an active run none of whose jobs is queued or
// running can only move on through advanceRun, which queues the pending
// jobs whose needs are done or completes the run; and a concurrency group
// with a waiting run but no active one starts its oldest waiting run. It
// returns how many runs and groups it repaired.
func (s *Server) reconcileRuns(ctx context.Context) (int, error) {
	var stuck []*model.WorkflowRun
	if err := s.db.NewSelect().Model(&stuck).
		Where("wr.status IN (?)", bun.List([]string{model.RunQueued, model.RunInProgress})).
		Where("NOT EXISTS (SELECT 1 FROM jobs AS j WHERE j.run_id = wr.id AND j.attempt = wr.attempt AND j.status IN (?))",
			bun.List([]string{model.JobQueued, model.JobInProgress})).
		Order("wr.id").Limit(500).Scan(ctx); err != nil {
		return 0, err
	}
	n := 0
	for _, run := range stuck {
		moved := false
		if err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := s.lockRun(ctx, tx, run); err != nil {
				return err
			}
			was := run.Status
			queued, err := s.advanceRun(ctx, tx, run)
			moved = queued || run.Status != was
			return err
		}); err != nil {
			return n, err
		}
		if moved {
			s.log.Warn("ci: repaired a stuck run", "run_id", run.ID, "status", run.Status)
			n++
		}
	}
	var groups []struct {
		RepoID int64  `bun:"repo_id"`
		Group  string `bun:"concurrency_group"`
	}
	if err := s.db.NewSelect().Model((*model.WorkflowRun)(nil)).ColumnExpr("DISTINCT wr.repo_id, wr.concurrency_group").
		Where("wr.status = ? AND wr.concurrency_group <> ''", model.RunWaiting).
		Where("NOT EXISTS (SELECT 1 FROM workflow_runs AS a WHERE a.repo_id = wr.repo_id AND a.concurrency_group = wr.concurrency_group AND a.status IN (?))",
			bun.List([]string{model.RunQueued, model.RunInProgress})).
		OrderExpr("wr.repo_id, wr.concurrency_group").Limit(500).Scan(ctx, &groups); err != nil {
		return n, err
	}
	for _, g := range groups {
		started := false
		if err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := s.lockCIRepo(ctx, tx, g.RepoID); err != nil {
				return err
			}
			var err error
			started, err = s.releaseGroup(ctx, tx, g.RepoID, g.Group)
			return err
		}); err != nil {
			return n, err
		}
		if started {
			s.log.Warn("ci: released an idle concurrency group", "repo_id", g.RepoID, "group", g.Group)
			n++
		}
	}
	return n, nil
}

// RunCIJanitor runs one janitor pass (tests).
func (s *Server) RunCIJanitor(ctx context.Context) error { return s.ciJanitor(ctx) }

// StartBackground runs the webhook worker and the CI janitor until ctx
// ends. Serve waits for them (see waitBackground) before returning.
func (s *Server) StartBackground(ctx context.Context) {
	s.bg.Add(2)
	go func() {
		defer s.bg.Done()
		s.runHookWorker(ctx)
	}()
	go func() {
		defer s.bg.Done()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.ciJanitor(ctx); err != nil && ctx.Err() == nil {
					s.log.Error("ci janitor", "err", err)
				}
			}
		}
	}()
}

// jobByToken finds the running job a job token belongs to.
func (s *Server) jobByToken(ctx context.Context, token string) (*model.Job, error) {
	if !strings.HasPrefix(token, runnerapi.JobTokenPrefix) {
		return nil, fmt.Errorf("not a job token")
	}
	j := new(model.Job)
	err := s.db.NewSelect().Model(j).Where("token_hash = ? AND status = ?", auth.HashToken(token), model.JobInProgress).Scan(ctx)
	return j, err
}

// registryHost is the container registry's host[:port]: the host of the
// public base URL, or "" when none is configured (the runner then uses
// the host it talks to).
func registryHost(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Host)
}

// imagePath is <namespace>/<repo>, the registry path of a repository's
// images.
func imagePath(org, repo string) string { return registry.ImagePath(org, repo, "") }
