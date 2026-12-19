package migrations

import (
	"context"

	"github.com/uptrace/bun"
)

// The webhook dispatcher only sends a webhook's oldest pending delivery. To
// find it without walking the webhook's whole delivery history (kept for
// 30 days), deliveries are indexed by status within a webhook.
func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewCreateIndex().Table("webhook_deliveries").Index("webhook_deliveries_hook_status_idx").
			Column("webhook_id", "status", "id").IfNotExists().Exec(ctx)
		return err
	}, func(ctx context.Context, db *bun.DB) error {
		_, err := db.NewDropIndex().Index("webhook_deliveries_hook_status_idx").IfExists().Exec(ctx)
		return err
	})
}
