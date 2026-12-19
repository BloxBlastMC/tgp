package migrations

import (
	"context"

	"github.com/uptrace/bun"
)

// Log chunks remember their blob's key. Each upload attempt writes its own
// key, so a retried upload racing the original can't overwrite or delete
// the chunk that won. Older chunks keep the derived key (empty column).
func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewAddColumn().Table("job_log_chunks").ColumnExpr("blob_key VARCHAR NOT NULL DEFAULT ''").Exec(ctx)
		return err
	}, func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewDropColumn().Table("job_log_chunks").Column("blob_key").Exec(ctx)
		return err
	})
}
