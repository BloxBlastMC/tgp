package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/api/apigen"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/storage"
)

// purgeAfterGrace runs the blob purge until it's done, as if the grace
// period had passed.
func purgeAfterGrace(t *testing.T, s *Server) {
	t.Helper()
	prev := s.ci.now
	base := s.now()
	s.ci.now = func() time.Time { return base.Add(blobDeleteGrace + time.Minute) }
	defer func() { s.ci.now = prev }()
	for {
		n, err := s.purgeBlobs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func blobExists(t *testing.T, s *Server, key string) bool {
	t.Helper()
	rc, err := s.store.Get(context.Background(), key)
	if errors.Is(err, storage.ErrNotFound) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	return true
}

func putBlobT(t *testing.T, s *Server, key, content string) {
	t.Helper()
	if err := s.store.Put(context.Background(), key, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
}

func pendingDeletions(t *testing.T, s *Server) []model.BlobDeletion {
	t.Helper()
	var rows []model.BlobDeletion
	if err := s.db.NewSelect().Model(&rows).Order("id").Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	return rows
}

// Deleting a release asset, replacing one or deleting a release removes
// the rows at once and the stored blobs only after the grace period.
func TestReleaseAssetBlobsDeletedAfterGrace(t *testing.T) {
	p := newPREnv(t)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Microsecond) // what the database keeps
	p.srv.ci.now = func() time.Time { return t0 }

	var rel apigen.Release
	p.mia.mustDo("POST", "/repos/game/releases", map[string]any{"tag": "v1.0", "draft": true}, 201).decode(t, &rel)
	id := itoa(rel.Id)
	assetKey := func(assetID int64) string {
		t.Helper()
		var key string
		if err := p.db.NewSelect().Model((*model.ReleaseAsset)(nil)).Column("blob_key").Where("id = ?", assetID).Scan(ctx, &key); err != nil {
			t.Fatal(err)
		}
		return key
	}
	var a, b, c apigen.ReleaseAsset
	p.mia.mustDo("POST", "/repos/game/releases/"+id+"/assets?name=a.zip", []byte("asset-a"), 201).decode(t, &a)
	p.mia.mustDo("POST", "/repos/game/releases/"+id+"/assets?name=b.zip", []byte("asset-b"), 201).decode(t, &b)
	keyA, keyB := assetKey(a.Id), assetKey(b.Id)

	// Delete a; replace b.
	p.mia.mustDo("DELETE", "/repos/game/releases/"+id+"/assets/"+itoa(a.Id), nil, 204)
	p.mia.mustDo("GET", "/repos/game/releases/"+id+"/assets/"+itoa(a.Id), nil, 404)
	p.mia.mustDo("POST", "/repos/game/releases/"+id+"/assets?name=b.zip&overwrite=true", []byte("asset-b2"), 201).decode(t, &c)
	keyC := assetKey(c.Id)
	if keyC == keyB {
		t.Fatal("the replacement reused the replaced asset's key")
	}
	if !blobExists(t, p.srv, keyA) || !blobExists(t, p.srv, keyB) {
		t.Fatal("a deleted asset's blob was deleted before the grace period")
	}
	q := pendingDeletions(t, p.srv)
	if len(q) != 2 || q[0].Key != keyA || q[1].Key != keyB || q[0].Prefix || !q[0].DueAt.Equal(t0.Add(blobDeleteGrace)) {
		t.Fatalf("queued deletions: %+v", q)
	}

	// Not due yet: a pass leaves everything.
	p.srv.ci.now = func() time.Time { return t0.Add(blobDeleteGrace - time.Minute) }
	if n, err := p.srv.purgeBlobs(ctx); err != nil || n != 0 {
		t.Fatalf("early purge: %d %v", n, err)
	}
	if !blobExists(t, p.srv, keyA) {
		t.Fatal("purged before due")
	}

	// Due: the janitor deletes them; the replacement stays.
	p.srv.ci.now = func() time.Time { return t0.Add(blobDeleteGrace + time.Minute) }
	p.srv.ci.lastRetention.Store(0)
	if err := p.srv.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	if blobExists(t, p.srv, keyA) || blobExists(t, p.srv, keyB) || !blobExists(t, p.srv, keyC) {
		t.Fatal("the janitor didn't delete exactly the due blobs")
	}
	if q := pendingDeletions(t, p.srv); len(q) != 0 {
		t.Fatalf("rows left: %+v", q)
	}

	// Deleting the release queues its remaining asset.
	p.srv.ci.now = func() time.Time { return t0 }
	p.mia.mustDo("DELETE", "/repos/game/releases/"+id, nil, 204)
	if q := pendingDeletions(t, p.srv); len(q) != 1 || q[0].Key != keyC {
		t.Fatalf("queued after deleting the release: %+v", q)
	}
	if !blobExists(t, p.srv, keyC) {
		t.Fatal("deleted before the grace period")
	}
	purgeAfterGrace(t, p.srv)
	if blobExists(t, p.srv, keyC) {
		t.Fatal("the release's asset survived the purge")
	}
}

// The purge deletes due keys and prefixes, accepts objects that are
// already gone, retries failures later without holding up the rest, and
// works in bounded batches.
func TestPurgeBlobs(t *testing.T) {
	e := newEnv(t)
	s := e.srv
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Microsecond) // what the database keeps
	s.ci.now = func() time.Time { return t0 }

	putBlobT(t, s, "artifacts/1/a.zip", "a")
	putBlobT(t, s, "ci-logs/7/000001-aa", "x")
	putBlobT(t, s, "ci-logs/7/000002-bb", "y")
	putBlobT(t, s, "ci-logs/70/000001-cc", "z") // shares the text prefix, not the key prefix
	putBlobT(t, s, "caches/1/later.tgz", "c")
	if err := s.deleteBlobsLater(ctx, s.db, "artifacts/1/a.zip", "artifacts/1/missing.zip", "bad/../key"); err != nil {
		t.Fatal(err)
	}
	if err := s.deletePrefixesLater(ctx, s.db, "ci-logs/7", "ci-logs/404"); err != nil {
		t.Fatal(err)
	}
	if err := s.deleteBlobsLater(ctx, s.db, "", "x"); err == nil {
		t.Fatal("an empty key was queued")
	}
	s.ci.now = func() time.Time { return t0.Add(time.Hour) }
	if err := s.deleteBlobsLater(ctx, s.db, "caches/1/later.tgz"); err != nil {
		t.Fatal(err)
	}

	due := t0.Add(blobDeleteGrace)
	s.ci.now = func() time.Time { return due }
	n, err := s.purgeBlobs(ctx)
	if err != nil || n != 4 {
		t.Fatalf("purge: %d %v", n, err)
	}
	if blobExists(t, s, "artifacts/1/a.zip") || blobExists(t, s, "ci-logs/7/000001-aa") || blobExists(t, s, "ci-logs/7/000002-bb") {
		t.Fatal("due blobs survived")
	}
	if !blobExists(t, s, "ci-logs/70/000001-cc") || !blobExists(t, s, "caches/1/later.tgz") {
		t.Fatal("a blob that wasn't due, or outside the prefix, was deleted")
	}
	q := pendingDeletions(t, s)
	if len(q) != 2 || q[0].Key != "bad/../key" || !q[0].DueAt.Equal(due.Add(blobPurgeRetry)) || q[1].Key != "caches/1/later.tgz" {
		t.Fatalf("left: %+v", q)
	}
	// Running again (another node, or after a crash) is harmless.
	if n, err := s.purgeBlobs(ctx); err != nil || n != 0 {
		t.Fatalf("second purge: %d %v", n, err)
	}

	// One pass handles at most blobPurgeBatches batches.
	if _, err := s.db.NewDelete().Model((*model.BlobDeletion)(nil)).Where("TRUE").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, blobPurgeBatch*blobPurgeBatches+7)
	for i := range keys {
		keys[i] = fmt.Sprintf("caches/2/%d.tgz", i)
	}
	if err := s.deleteBlobsLater(ctx, s.db, keys...); err != nil {
		t.Fatal(err)
	}
	s.ci.now = func() time.Time { return due.Add(2 * blobDeleteGrace) }
	if n, err := s.purgeBlobs(ctx); err != nil || n != blobPurgeBatch*blobPurgeBatches {
		t.Fatalf("bounded pass: %d %v", n, err)
	}
	if n, err := s.purgeBlobs(ctx); err != nil || n != 7 {
		t.Fatalf("next pass: %d %v", n, err)
	}
}

// Expired logs, artifacts and caches lose their rows at once and their
// blobs after the grace period.
func TestRetentionDefersBlobDeletes(t *testing.T) {
	e := newEnv(t)
	s := e.srv
	ctx := context.Background()
	admin, _ := e.setup()
	admin.mustDo("POST", "/repos", map[string]any{"name": "game", "auto_init": true}, 201)
	repo, err := s.repos.Get(ctx, s.db, "game")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().Truncate(time.Second)
	s.ci.now = func() time.Time { return t0 }

	run := &model.WorkflowRun{RepoID: repo.ID, Number: 1, WorkflowPath: ".tgp/workflows/x.yml", WorkflowName: "x", Event: "push",
		Ref: "refs/heads/main", HeadSHA: strings.Repeat("a", 40), Status: model.RunCompleted, Conclusion: model.ConclusionSuccess,
		Attempt: 1, CreatedAt: t0, UpdatedAt: t0}
	if _, err := s.db.NewInsert().Model(run).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	done := t0.Add(-200 * 24 * time.Hour)
	job := &model.Job{RunID: run.ID, RepoID: repo.ID, Attempt: 1, Key: "j", Name: "j", Status: model.JobCompleted,
		Conclusion: model.ConclusionSuccess, CreatedAt: done, CompletedAt: &done, LogLines: 1, LogBytes: 1}
	if _, err := s.db.NewInsert().Model(job).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	chunkKey := logChunkKey(job.ID, 1) + "-abc"
	putBlobT(t, s, chunkKey, "0\t0\tline\n")
	if _, err := s.db.NewInsert().Model(&model.JobLogChunk{JobID: job.ID, Seq: 1, FirstLine: 1, LineCount: 1, Bytes: 1, BlobKey: chunkKey, CreatedAt: done}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	artKey := blobKey("artifacts", repo.ID, ".zip")
	putBlobT(t, s, artKey, "zip")
	if _, err := s.db.NewInsert().Model(&model.Artifact{RepoID: repo.ID, RunID: run.ID, JobName: "j", Attempt: 1, Name: "out",
		Size: 3, BlobKey: artKey, CreatedAt: done, ExpiresAt: t0.Add(-time.Hour)}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	cacheKey := blobKey("caches", repo.ID, ".tgz")
	putBlobT(t, s, cacheKey, "tgz")
	if _, err := s.db.NewInsert().Model(&model.CacheEntry{RepoID: repo.ID, Ref: "refs/heads/main", Key: "k", Version: "v",
		Size: 3, BlobKey: cacheKey, CreatedAt: done, LastUsedAt: done}).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	if err := s.RunCIJanitor(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range []any{(*model.JobLogChunk)(nil), (*model.Artifact)(nil), (*model.CacheEntry)(nil)} {
		if n, err := s.db.NewSelect().Model(m).Count(ctx); err != nil || n != 0 {
			t.Fatalf("%T rows left: %d %v", m, n, err)
		}
	}
	for _, k := range []string{chunkKey, artKey, cacheKey} {
		if !blobExists(t, s, k) {
			t.Fatalf("%s deleted before the grace period", k)
		}
	}
	got := map[string]bool{}
	for _, d := range pendingDeletions(t, s) {
		got[fmt.Sprintf("%s %v", d.Key, d.Prefix)] = true
	}
	for _, want := range []string{logPrefix(job.ID) + " true", artKey + " false", cacheKey + " false"} {
		if !got[want] {
			t.Fatalf("%s not queued: %v", want, got)
		}
	}
	purgeAfterGrace(t, s)
	for _, k := range []string{chunkKey, artKey, cacheKey} {
		if blobExists(t, s, k) {
			t.Fatalf("%s survived the purge", k)
		}
	}
}

// Deleting a repository queues its blob prefixes, including its jobs'
// logs, in the deleting transaction.
func TestRepoDeleteDefersBlobDeletes(t *testing.T) {
	e := newEnv(t)
	s := e.srv
	ctx := context.Background()
	admin, _ := e.setup()
	admin.mustDo("POST", "/repos", map[string]any{"name": "game", "auto_init": true}, 201)
	repo, err := s.repos.Get(ctx, s.db, "game")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run := &model.WorkflowRun{RepoID: repo.ID, Number: 1, WorkflowPath: ".tgp/workflows/x.yml", WorkflowName: "x", Event: "push",
		Ref: "refs/heads/main", HeadSHA: strings.Repeat("a", 40), Status: model.RunCompleted, Attempt: 1, CreatedAt: now, UpdatedAt: now}
	if _, err := s.db.NewInsert().Model(run).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	job := &model.Job{RunID: run.ID, RepoID: repo.ID, Attempt: 1, Key: "j", Name: "j", Status: model.JobCompleted, CreatedAt: now}
	if _, err := s.db.NewInsert().Model(job).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	reused := &model.Job{RunID: run.ID, RepoID: repo.ID, Attempt: 2, Key: "j", Name: "j", Status: model.JobCompleted, CreatedAt: now, ReusedFromID: &job.ID}
	if _, err := s.db.NewInsert().Model(reused).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	logKey := logChunkKey(job.ID, 1) + "-abc"
	assetKey := blobKey("releases", repo.ID, "")
	putBlobT(t, s, logKey, "log")
	putBlobT(t, s, assetKey, "asset")

	admin.mustDo("DELETE", "/repos/game", nil, 204)
	got := map[string]bool{}
	for _, d := range pendingDeletions(t, s) {
		if !d.Prefix {
			t.Fatalf("queued a key: %+v", d)
		}
		got[d.Key] = true
	}
	want := []string{logPrefix(job.ID)}
	for _, p := range repoBlobPrefixes {
		want = append(want, fmt.Sprintf("%s/%d", p, repo.ID))
	}
	if len(got) != len(want) {
		t.Fatalf("queued %v, want %v", got, want)
	}
	for _, w := range want {
		if !got[w] {
			t.Fatalf("queued %v, want %v", got, want)
		}
	}
	if !blobExists(t, s, logKey) || !blobExists(t, s, assetKey) {
		t.Fatal("deleted before the grace period")
	}
	purgeAfterGrace(t, s)
	if blobExists(t, s, logKey) || blobExists(t, s, assetKey) {
		t.Fatal("the repository's blobs survived the purge")
	}
}
