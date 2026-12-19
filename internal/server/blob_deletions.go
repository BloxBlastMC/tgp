package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
)

// Stored objects aren't deleted together with the rows that reference
// them but blobDeleteGrace later (deleteBlobsLater, deletePrefixesLater;
// purgeBlobs does the deleting). A backup dumps the database first and
// copies blob storage afterwards: an object deleted in between would be
// referenced by the dump yet missing from the archive. With a grace period
// longer than any backup takes, every object the dump refers to is still
// in storage when it's copied. A restored blob_deletions row is simply
// processed by the restored server.
//
// A deferred delete must never hit an object written again under the same
// key after it was queued, so only keys that are never reused may be
// queued: keys with a random part (blobKey, log chunk keys, registry blob
// generations), or prefixes named after an ID the database never hands
// out again (see backup's id high-water marks, which keep that true across
// a restore). Objects no committed row ever referenced (a failed upload's
// leftovers) are deleted at once instead: no dump can refer to them. So
// are registry upload parts, which would otherwise hold storage the quota
// no longer counts (see regDeleteUploadParts).

// blobDeleteGrace is how long a stored object outlives the rows that
// referenced it.
const blobDeleteGrace = 24 * time.Hour

const (
	// blobPurgeBatch and blobPurgeBatches bound one purgeBlobs pass.
	blobPurgeBatch   = 250
	blobPurgeBatches = 2
	// blobPurgeRetry is how long a deletion that failed waits before
	// it's tried again, so it doesn't hold up the others.
	blobPurgeRetry = time.Hour
	// blobQueueBatch is the most rows queued per INSERT.
	blobQueueBatch = 500
)

// deleteBlobsLater queues stored objects for deletion after the grace
// period. Call it in the transaction that deletes the rows referencing
// them (or after it committed), never before: a backup dumping the
// database in between would restore rows whose objects the restored server
// then deletes. The keys must never be written again (see above).
func (s *Server) deleteBlobsLater(ctx context.Context, db bun.IDB, keys ...string) error {
	return s.queueBlobDeletions(ctx, db, false, keys)
}

// deletePrefixesLater is deleteBlobsLater for every object under each
// prefix + "/". Nothing may ever be written under the prefixes again.
func (s *Server) deletePrefixesLater(ctx context.Context, db bun.IDB, prefixes ...string) error {
	return s.queueBlobDeletions(ctx, db, true, prefixes)
}

func (s *Server) queueBlobDeletions(ctx context.Context, db bun.IDB, prefix bool, keys []string) error {
	due := s.now().Add(blobDeleteGrace)
	for len(keys) > 0 {
		n := min(len(keys), blobQueueBatch)
		rows := make([]model.BlobDeletion, n)
		for i, k := range keys[:n] {
			if strings.Trim(k, "/") == "" {
				return errors.New("refusing to queue the deletion of an empty storage key")
			}
			rows[i] = model.BlobDeletion{Key: k, Prefix: prefix, DueAt: due}
		}
		if _, err := db.NewInsert().Model(&rows).Exec(ctx); err != nil {
			return fmt.Errorf("queue blob deletions: %w", err)
		}
		keys = keys[n:]
	}
	return nil
}

// purgeBlobs deletes the stored objects whose deletion is due, in bounded
// batches, and returns how many entries it completed. A row goes only
// after its object is gone. It's idempotent and safe to run on several
// server nodes at once: deleting an object that's already gone (by another
// node, or before a crash left its row behind) succeeds in every backend.
func (s *Server) purgeBlobs(ctx context.Context) (int, error) {
	now := s.now()
	done := 0
	for range blobPurgeBatches {
		var due []model.BlobDeletion
		if err := s.db.NewSelect().Model(&due).Where("due_at <= ?", now).Order("due_at", "id").
			Limit(blobPurgeBatch).Scan(ctx); err != nil {
			return done, err
		}
		var ok, failed []int64
		for _, d := range due {
			if ctx.Err() != nil {
				break
			}
			var err error
			switch {
			case strings.Trim(d.Key, "/") == "":
				err = errors.New("empty key")
			case d.Prefix:
				err = s.store.DeletePrefix(ctx, d.Key)
			default:
				err = s.store.Delete(ctx, d.Key)
			}
			if err != nil {
				s.log.Warn("delete stored blob", "key", d.Key, "prefix", d.Prefix, "err", err)
				failed = append(failed, d.ID)
				continue
			}
			ok = append(ok, d.ID)
		}
		if len(ok) > 0 {
			if _, err := s.db.NewDelete().Model((*model.BlobDeletion)(nil)).Where("id IN (?)", bun.List(ok)).Exec(ctx); err != nil {
				return done, err
			}
			done += len(ok)
		}
		if len(failed) > 0 {
			if _, err := s.db.NewUpdate().Model((*model.BlobDeletion)(nil)).Set("due_at = ?", now.Add(blobPurgeRetry)).
				Where("id IN (?)", bun.List(failed)).Exec(ctx); err != nil {
				return done, err
			}
		}
		if err := ctx.Err(); err != nil {
			return done, err
		}
		if len(due) < blobPurgeBatch {
			break
		}
	}
	return done, nil
}

// repoBlobPrefixes are the storage prefixes, each followed by
// "/<repository ID>", holding a repository's artifacts, caches, release
// assets and registry uploads in progress.
var repoBlobPrefixes = []string{"artifacts", "caches", "releases", "registry/uploads"}

// deleteRepoBlobsLater queues the blobs of a repository being deleted in
// tx: everything under its ID's prefixes and its jobs' logs. Repository
// and job IDs are never handed out again (AUTOINCREMENT on SQLite,
// sequences on PostgreSQL, and restores keep the high-water marks), so
// nothing is ever written under these prefixes afterwards. Registry blobs
// are shared by all repositories; the garbage collector frees those.
func (s *Server) deleteRepoBlobsLater(ctx context.Context, tx bun.Tx, repoID int64) error {
	prefixes := make([]string, 0, len(repoBlobPrefixes))
	for _, p := range repoBlobPrefixes {
		prefixes = append(prefixes, p+"/"+strconv.FormatInt(repoID, 10))
	}
	if err := s.deletePrefixesLater(ctx, tx, prefixes...); err != nil {
		return err
	}
	// One prefix per job with logs of its own that weren't expired yet
	// (expiry queued those), straight from the jobs table: a repository
	// may have many.
	_, err := tx.NewRaw(`INSERT INTO blob_deletions ("key", prefix, due_at)
		SELECT ? || CAST(id AS VARCHAR), ?, ? FROM jobs
		WHERE repo_id = ? AND NOT logs_deleted AND reused_from_id IS NULL`,
		logPrefixRoot, true, s.now().Add(blobDeleteGrace), repoID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("queue blob deletions: %w", err)
	}
	return nil
}
