package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/uptrace/bun"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/apierr"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/ci/workflow"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/registry"
)

const registrySettingsKey = "registry_settings"

// registrySettings are the admin-editable registry limits, stored as JSON
// in server_settings.
type registrySettings struct {
	// QuotaMB caps the blobs each repository's images hold (0 = no cap).
	QuotaMB int `json:"quota_mb"`
	// UntaggedRetentionDays: untagged manifests (not part of a tagged
	// index) older than this are deleted.
	UntaggedRetentionDays int `json:"untagged_retention_days"`
	// KeepLastTags > 0 keeps only the newest N tags matching
	// KeepLastTagsPatterns per image; older ones are deleted (their
	// manifests then age out as untagged).
	KeepLastTags         int      `json:"keep_last_tags"`
	KeepLastTagsPatterns []string `json:"keep_last_tags_patterns"`
}

func defaultRegistrySettings() registrySettings {
	return registrySettings{QuotaMB: 10240, UntaggedRetentionDays: 7, KeepLastTags: 0, KeepLastTagsPatterns: []string{"g*"}}
}

func (c registrySettings) validate() error {
	switch {
	case c.QuotaMB < 0:
		return apierr.Validation("quota_mb can't be negative")
	case c.UntaggedRetentionDays < 1:
		return apierr.Validation("untagged_retention_days must be at least 1")
	case c.KeepLastTags < 0:
		return apierr.Validation("keep_last_tags can't be negative")
	case len(c.KeepLastTagsPatterns) > 20:
		return apierr.Validation("at most 20 keep_last_tags_patterns")
	}
	for _, p := range c.KeepLastTagsPatterns {
		if strings.TrimSpace(p) == "" || len(p) > 128 {
			return apierr.Validation("keep_last_tags_patterns entries must be 1-128 characters")
		}
	}
	return nil
}

// regState caches the registry settings.
type regState struct {
	mu  sync.Mutex
	v   registrySettings
	at  time.Time
	set bool
	// testHook, if set (tests only, before serving), is called at points
	// where races are tested: "blob-stored" after an upload stored a blob
	// copy (key) and before recording it, "gc-blob-unrecorded" after the
	// garbage collector deleted a blob's row and before deleting its key,
	// "manifest-put" before a manifest push (digest) opens its transaction,
	// "gc-manifests-selected" after the garbage collector selected untagged
	// manifests and before opening the transaction that deletes them.
	testHook func(event, digest, key string)
	// heartbeat overrides uploadHeartbeat (tests).
	heartbeat time.Duration
}

func (s *Server) registrySettings(ctx context.Context) (registrySettings, error) {
	c := &s.reg
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set && time.Since(c.at) < 5*time.Second {
		return c.v, nil
	}
	v := defaultRegistrySettings()
	var row model.ServerSetting
	err := s.db.NewSelect().Model(&row).Where("key = ?", registrySettingsKey).Scan(ctx)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return v, err
	default:
		if err := json.Unmarshal([]byte(row.Value), &v); err != nil {
			s.log.Warn("invalid stored registry settings; using defaults", "err", err)
			v = defaultRegistrySettings()
		}
	}
	c.v, c.at, c.set = v, time.Now(), true
	return v, nil
}

func (s *Server) saveRegistrySettings(ctx context.Context, v registrySettings) error {
	b, _ := json.Marshal(v)
	row := &model.ServerSetting{Key: registrySettingsKey, Value: string(b), UpdatedAt: time.Now().UTC()}
	if _, err := s.db.NewInsert().Model(row).On("CONFLICT (key) DO UPDATE").Set("value = EXCLUDED.value, updated_at = EXCLUDED.updated_at").Exec(ctx); err != nil {
		return err
	}
	s.reg.mu.Lock()
	s.reg.v, s.reg.at, s.reg.set = v, time.Now(), true
	s.reg.mu.Unlock()
	return nil
}

// regHost is the registry's host[:port] for display (docker pull lines),
// from the public base URL.
func (s *Server) regHost(ctx context.Context) string {
	return registryHost(s.publicBaseURL(ctx))
}

// hooksPackage queues a package webhook (published or deleted).
func (s *Server) hooksPackage(ctx context.Context, t *regTarget, m *model.RegistryManifest, tag, action string, actor *model.User) {
	if !s.hasHooks(ctx, t.repo.ID, "package") {
		return
	}
	oi := s.loadOrgInfo(ctx)
	path := registry.ImagePath(oi.owner, t.repo.Name, t.image)
	ref := path
	if h := registryHost(oi.base); h != "" {
		ref = h + "/" + path
	}
	pkg := map[string]any{
		"name": t.image, "path": path, "image": ref, "digest": m.Digest, "media_type": m.MediaType, "size": m.ImageSize,
		"html_url": strings.TrimRight(oi.base, "/") + "/" + t.repo.Name + "/packages",
	}
	if tag != "" {
		pkg["tag"] = tag
		pkg["image"] = ref + ":" + tag
	}
	s.emit(ctx, nil, t.repo, actor, "package", action, map[string]any{"package": pkg})
}

// registryGC applies retention and frees storage: stale uploads, surplus
// tags, old untagged manifests, blob links nothing uses and blobs no image
// links any more. Blob links and blobs get a grace period so pushes in
// progress (layers first, manifest last) aren't collected.
func (s *Server) registryGC(ctx context.Context) error {
	rs, err := s.registrySettings(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	// 1. Uploads no request has worked on for a day (see regHeartbeat;
	// starting an upload discards the repository's idle ones sooner).
	var stale []struct {
		model.RegistryUpload
		RepoID int64 `bun:"repo_id"`
	}
	if err := s.db.NewSelect().TableExpr("registry_uploads AS ru").Join("JOIN registry_images AS ri ON ri.id = ru.image_id").
		ColumnExpr("ru.*, ri.repo_id").Where("ru.updated_at < ?", now.Add(-24*time.Hour)).Limit(500).Scan(ctx, &stale); err != nil {
		return fmt.Errorf("stale uploads: %w", err)
	}
	for i := range stale {
		s.regDropUpload(ctx, stale[i].RepoID, &stale[i].RegistryUpload)
	}
	// 2. keep_last_tags.
	if rs.KeepLastTags > 0 && len(rs.KeepLastTagsPatterns) > 0 {
		var tags []*model.RegistryTag
		if err := s.db.NewSelect().Model(&tags).Order("image_id", "updated_at DESC", "id DESC").Scan(ctx); err != nil {
			return err
		}
		seen := map[int64]int{}
		var drop []int64
		for _, t := range tags {
			match := false
			for _, p := range rs.KeepLastTagsPatterns {
				if workflow.MatchGlob(p, t.Name) {
					match = true
					break
				}
			}
			if !match {
				continue
			}
			seen[t.ImageID]++
			if seen[t.ImageID] > rs.KeepLastTags {
				drop = append(drop, t.ID)
			}
		}
		for len(drop) > 0 {
			n := min(len(drop), 500)
			if _, err := s.db.NewDelete().Model((*model.RegistryTag)(nil)).Where("id IN (?)", bun.List(drop[:n])).Exec(ctx); err != nil {
				return err
			}
			drop = drop[n:]
		}
	}
	// 3. Untagged manifests past retention that no index in their image
	// lists. Deleting an index can orphan its children, hence the loop.
	// Their blob links get a fresh grace period (see regTouchLinks).
	// The candidates are re-checked in the deleting transaction, after
	// locking them, so a tag or an index pushed meanwhile keeps them (see
	// regLockManifestsQuery).
	cutoff := now.Add(-time.Duration(rs.UntaggedRetentionDays) * 24 * time.Hour)
	const untagged = `rm.created_at < ? AND NOT EXISTS (SELECT 1 FROM registry_tags t WHERE t.manifest_id = rm.id)
		AND NOT ` + regListedByIndex
	pg := s.db.IsPostgres()
	for i := 0; i < 5; i++ {
		var ids []int64
		if err := s.db.NewSelect().Model((*model.RegistryManifest)(nil)).Column("rm.id").Where(untagged, cutoff).
			Limit(1000).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("untagged manifests: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		s.regHook("gc-manifests-selected", "", "")
		err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := regTouchLinks(ctx, tx, pg, now, ids); err != nil {
				return err
			}
			if pg {
				var locked []int64
				if err := regLockManifestsQuery(tx, ids).Scan(ctx, &locked); err != nil {
					return err
				}
			}
			_, err := tx.NewDelete().Model((*model.RegistryManifest)(nil)).Where("rm.id IN (?)", bun.List(ids)).
				Where(untagged, cutoff).Exec(ctx)
			return err
		})
		if err != nil {
			return fmt.Errorf("untagged manifests: %w", err)
		}
	}
	// 4. Blob links no manifest of the image uses (abandoned pushes,
	// deleted manifests), a day after they were last pushed, used by a
	// manifest push or freed by a manifest delete.
	//
	// On PostgreSQL the candidates are locked first, in the (image, digest)
	// order manifest pushes lock links in (regTouchLinks), so the two can't
	// deadlock; the delete then re-checks with a fresh snapshot. A link a
	// push used meanwhile has a new created_at and is kept.
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		cutoff := now.Add(-24 * time.Hour)
		if s.db.IsPostgres() {
			var ids []int64
			if err := regLockUnusedLinksQuery(tx, cutoff).Scan(ctx, &ids); err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
		}
		_, err := tx.NewDelete().Model((*model.RegistryImageBlob)(nil)).ApplyQueryBuilder(regUnusedLinks(cutoff)).Exec(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("blob links: %w", err)
	}
	// 5. Blobs nothing links or references, after an hour.
	var orphans []model.RegistryBlob
	if err := s.db.NewSelect().Model(&orphans).Column("digest", "gen").
		Where("created_at < ?", now.Add(-time.Hour)).
		Where("NOT EXISTS (SELECT 1 FROM registry_image_blobs ib WHERE ib.digest = rb.digest)").
		Where("NOT EXISTS (SELECT 1 FROM registry_manifest_refs r WHERE r.digest = rb.digest)").
		Limit(1000).Scan(ctx); err != nil {
		return fmt.Errorf("orphan blobs: %w", err)
	}
	for _, b := range orphans {
		// The row goes in one conditional statement that re-checks
		// nothing links or references the blob, and the stored copy is
		// queued for deletion in the same transaction (deleted after the
		// grace period; see deleteBlobsLater). An upload of the same blob
		// links it and then checks the row is still there, storing it
		// again if not; a manifest push requires the row. A blob stored
		// again gets a new generation, so its key is never the one queued
		// here (blobs from before generations have the digest's key, which
		// is never written again either).
		key := blobStorageKey(b.Digest, b.Gen)
		removed := false
		err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			res, err := tx.NewDelete().Model((*model.RegistryBlob)(nil)).Where("digest = ? AND gen = ?", b.Digest, b.Gen).
				Where("NOT EXISTS (SELECT 1 FROM registry_image_blobs ib WHERE ib.digest = rb.digest)").
				Where("NOT EXISTS (SELECT 1 FROM registry_manifest_refs r WHERE r.digest = rb.digest)").Exec(ctx)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			removed = true
			return s.deleteBlobsLater(ctx, tx, key)
		})
		if err != nil {
			return err
		}
		if removed {
			s.regHook("gc-blob-unrecorded", b.Digest, key)
		}
	}
	// 6. Images left empty.
	if _, err := s.db.NewDelete().Model((*model.RegistryImage)(nil)).
		Where("updated_at < ?", now.Add(-24*time.Hour)).
		Where("NOT EXISTS (SELECT 1 FROM registry_manifests m WHERE m.image_id = ri.id)").
		Where("NOT EXISTS (SELECT 1 FROM registry_image_blobs ib WHERE ib.image_id = ri.id)").
		Where("NOT EXISTS (SELECT 1 FROM registry_uploads u WHERE u.image_id = ri.id)").Exec(ctx); err != nil {
		return fmt.Errorf("empty images: %w", err)
	}
	return nil
}

// RunRegistryGC runs one garbage collection pass (tests).
func (s *Server) RunRegistryGC(ctx context.Context) error { return s.registryGC(ctx) }

// regUnusedLinks matches blob links (rib) no manifest of their image uses,
// last touched before cutoff.
func regUnusedLinks(cutoff time.Time) func(bun.QueryBuilder) bun.QueryBuilder {
	return func(q bun.QueryBuilder) bun.QueryBuilder {
		return q.Where("rib.created_at < ?", cutoff).
			Where(`NOT EXISTS (SELECT 1 FROM registry_manifest_refs r JOIN registry_manifests m ON m.id = r.manifest_id
			WHERE m.image_id = rib.image_id AND r.digest = rib.digest)`)
	}
}

// regLockUnusedLinksQuery locks (PostgreSQL) the unused blob links in the
// (image, digest) order manifest pushes lock links in.
func regLockUnusedLinksQuery(tx bun.IDB, cutoff time.Time) *bun.SelectQuery {
	return tx.NewSelect().Model((*model.RegistryImageBlob)(nil)).ColumnExpr("rib.image_id").
		ApplyQueryBuilder(regUnusedLinks(cutoff)).Order("rib.image_id", "rib.digest").For("UPDATE OF rib")
}
