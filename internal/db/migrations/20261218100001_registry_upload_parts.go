package migrations

import (
	"context"

	"github.com/uptrace/bun"
)

// Registry upload parts get random storage-key suffixes (one per part,
// comma separated) so concurrent chunk uploads to the same upload never
// write the same key.
func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewAddColumn().Table("registry_uploads").ColumnExpr("part_ids VARCHAR NOT NULL DEFAULT ''").Exec(ctx)
		return err
	}, func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewDropColumn().Table("registry_uploads").Column("part_ids").Exec(ctx)
		return err
	})
}
