package sqlite_test

import (
	"context"
	"errors"
	"testing"

	"voxhold-backend/internal/channel"
	channelsqlite "voxhold-backend/internal/channel/sqlite"
	"voxhold-backend/internal/testdb"
)

func TestGetSlowmodeDeniesInaccessibleRestrictedChannel(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	repo := channelsqlite.NewRepository(db)

	if _, err := repo.SetAccess(ctx, 1, 2, 1, channel.Access{Restricted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetSlowmode(ctx, 1, 2, 1); err != nil {
		t.Fatalf("authorized user denied: %v", err)
	}
	if _, err := repo.GetSlowmode(ctx, 1, 2, 2); !errors.Is(err, channel.ErrNotFound) {
		t.Fatalf("unauthorized user got %v, want channel.ErrNotFound", err)
	}
}
