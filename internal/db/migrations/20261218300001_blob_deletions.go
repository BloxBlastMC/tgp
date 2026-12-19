package migrations

import (
	"context"
	"time"

	"github.com/uptrace/bun"
)

// Stored objects are no longer deleted together with the rows referencing
// them but a grace period later: blob_deletions queues the keys (or
// prefixes) and their due time. A backup dumps the database before copying
// blob storage, so an object deleted in between would be referenced by the
// dump yet missing from the archive; with the grace period longer than any
// backup, it is still there.

type blobDeletionsV1 struct {
	bun.BaseModel `bun:"table:blob_deletions"`

	ID     int64     `bun:"id,pk,autoincrement"`
	Key    string    `bun:"key,notnull"`
	Prefix bool      `bun:"prefix,notnull,default:false"`
	DueAt  time.Time `bun:"due_at,notnull"`
}

func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.NewCreateTable().Model((*blobDeletionsV1)(nil)).Exec(ctx); err != nil {
				return err
			}
			_, err := tx.NewCreateIndex().Model((*blobDeletionsV1)(nil)).Index("blob_deletions_due_idx").
				Column("due_at", "id").Exec(ctx)
			return err
		})
	}, func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewDropTable().Model((*blobDeletionsV1)(nil)).IfExists().Exec(ctx)
		return err
	})
}
