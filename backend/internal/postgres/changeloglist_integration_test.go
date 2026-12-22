//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/lasseh/whynoipv6/internal/postgres/db"
	"github.com/lasseh/whynoipv6/internal/postgres/pgtest"
)

// TestChangelogByCountryIsPlannedPerCall: a named statement would end up on
// one cached plan for every country, which reads the whole window for a small
// one. One connection, so the statement would have to be on it.
func TestChangelogByCountryIsPlannedPerCall(t *testing.T) {
	ctx := context.Background()
	cfg := pgtest.NewDB(t).Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if _, err := ChangelogByCountry(ctx, pool, 1); err != nil {
		t.Fatal(err)
	}
	var named int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM pg_prepared_statements WHERE statement = $1", db.ChangelogByCountry).Scan(&named); err != nil {
		t.Fatal(err)
	}
	if named != 0 {
		t.Error("ChangelogByCountry left a named prepared statement, so its plan is cached")
	}
}
