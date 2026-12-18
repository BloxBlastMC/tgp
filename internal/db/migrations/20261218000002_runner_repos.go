package migrations

import (
	"context"

	"github.com/uptrace/bun"
)

// Runner repository restrictions: an admin can limit a runner to some
// repositories, so a host job (which can read the runner's token) can't
// use the runner to receive other repositories' jobs and secrets.
// runners.restrict_repos says whether the runner is restricted; when it
// is, the runner runs only jobs of the repositories in runner_repos, and
// none at all once those are deleted (a restriction never lapses into
// "all repositories" by deleting the repositories it names).

type runnerReposV1 struct {
	bun.BaseModel `bun:"table:runner_repos"`

	RunnerID int64 `bun:"runner_id,pk"`
	RepoID   int64 `bun:"repo_id,pk"`
}

func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.NewAddColumn().Table("runners").ColumnExpr("restrict_repos BOOLEAN NOT NULL DEFAULT FALSE").Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewCreateTable().Model((*runnerReposV1)(nil)).
				ForeignKey(`("runner_id") REFERENCES "runners" ("id") ON DELETE CASCADE`).
				ForeignKey(`("repo_id") REFERENCES "repos" ("id") ON DELETE CASCADE`).Exec(ctx); err != nil {
				return err
			}
			_, err := tx.NewCreateIndex().Model((*runnerReposV1)(nil)).Index("runner_repos_repo_id_idx").Column("repo_id").Exec(ctx)
			return err
		})
	}, func(ctx context.Context, db *bun.DB) error {
		if _, err := db.NewDropTable().Model((*runnerReposV1)(nil)).IfExists().Exec(ctx); err != nil {
			return err
		}
		_, err := db.NewDropColumn().Table("runners").Column("restrict_repos").Exec(ctx)
		return err
	})
}
