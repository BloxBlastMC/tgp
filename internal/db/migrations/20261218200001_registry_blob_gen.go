package migrations

import (
	"context"

	"github.com/uptrace/bun"
)

// Registry blobs get a random generation, part of their storage key, so a
// blob stored again after the garbage collector removed its row never
// shares a key with the copy the collector is about to delete. Existing
// rows get an empty generation (the key derived from the digest alone).
func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewAddColumn().Table("registry_blobs").ColumnExpr("gen VARCHAR NOT NULL DEFAULT ''").Exec(ctx)
		return err
	}, func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewDropColumn().Table("registry_blobs").Column("gen").Exec(ctx)
		return err
	})
}
