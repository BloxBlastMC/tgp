package backup_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"git.taile67276.ts.net/BloxBlast/tgp/internal/backup"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/db"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/model"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/storage"
	"git.taile67276.ts.net/BloxBlast/tgp/internal/testserver"
)

// A blob deleted before a backup is only queued for deletion, so the
// backup still holds it; the restore keeps the queue, and numbers new rows
// past every id the backed-up server handed out, so a prefix queued for a
// deleted repository never names a new one.
func TestBackupKeepsBlobsPendingDeletion(t *testing.T) {
	src := testserver.Start(t)
	populate(t, src)
	ctx := context.Background()
	admin := src.Login("admin", testserver.AdminPassword)

	var rel struct {
		ID     int64 `json:"id"`
		Assets []struct {
			ID int64 `json:"id"`
		} `json:"assets"`
	}
	admin.Do(http.MethodGet, "/repos/Game/releases/tags/v1.0", nil, &rel)
	if len(rel.Assets) != 1 {
		t.Fatalf("release: %+v", rel)
	}
	var key string
	if err := src.DB.NewSelect().Model((*model.ReleaseAsset)(nil)).Column("blob_key").Where("id = ?", rel.Assets[0].ID).Scan(ctx, &key); err != nil {
		t.Fatal(err)
	}
	admin.Do(http.MethodDelete, "/repos/Game/releases/"+strconv.FormatInt(rel.ID, 10)+"/assets/"+strconv.FormatInt(rel.Assets[0].ID, 10), nil, nil)

	// The repository with the highest id is deleted.
	admin.Do(http.MethodPost, "/repos", map[string]any{"name": "doomed"}, nil)
	var doomed int64
	if err := src.DB.NewSelect().Model((*model.Repo)(nil)).Column("id").Where("lower_name = 'doomed'").Scan(ctx, &doomed); err != nil {
		t.Fatal(err)
	}
	admin.Do(http.MethodDelete, "/repos/doomed", nil, nil)

	var pending []model.BlobDeletion
	if err := src.DB.NewSelect().Model(&pending).Order("id").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range pending {
		found = found || (p.Key == key && !p.Prefix)
	}
	if !found {
		t.Fatalf("the asset's blob %s isn't queued: %+v", key, pending)
	}

	var buf bytes.Buffer
	m, st, err := backup.Create(ctx, &buf, backup.Options{Config: src.Config, DB: src.DB, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if st.Blobs != 1 {
		t.Fatalf("backup holds %d blobs, want the deleted asset's", st.Blobs)
	}
	if m.Sequences["repos"] < doomed {
		t.Fatalf("repos high-water %d, deleted repository %d", m.Sequences["repos"], doomed)
	}

	dir := t.TempDir()
	cfg := testserver.Config(dir)
	d, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := storage.NewLocal(filepath.Join(dir, "storage"))
	if _, _, err := backup.Restore(ctx, bytes.NewReader(buf.Bytes()), backup.RestoreOptions{Config: cfg, DB: d, Store: store, Log: quiet}); err != nil {
		t.Fatal(err)
	}
	rc, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("the restored storage lacks the blob pending deletion: %v", err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "asset-bytes" {
		t.Fatalf("restored blob %q", b)
	}
	rc.Close()
	var restored []model.BlobDeletion
	if err := d.NewSelect().Model(&restored).Order("id").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if len(restored) != len(pending) {
		t.Fatalf("restored %d pending deletions, had %d", len(restored), len(pending))
	}
	for i := range pending {
		if restored[i].Key != pending[i].Key || restored[i].Prefix != pending[i].Prefix || !restored[i].DueAt.Equal(pending[i].DueAt) {
			t.Fatalf("pending deletion %d restored as %+v, was %+v", i, restored[i], pending[i])
		}
	}
	d.Close()

	// A repository created on the restored server gets a new id.
	s := testserver.StartIn(t, dir)
	s.Login("admin", testserver.AdminPassword).Do(http.MethodPost, "/repos", map[string]any{"name": "fresh"}, nil)
	var fresh int64
	if err := s.DB.NewSelect().Model((*model.Repo)(nil)).Column("id").Where("lower_name = 'fresh'").Scan(ctx, &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh <= doomed {
		t.Fatalf("the restored server gave id %d to a new repository; %d was the deleted one's", fresh, doomed)
	}
}
