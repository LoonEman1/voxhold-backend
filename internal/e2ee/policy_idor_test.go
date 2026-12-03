package e2ee

import (
	"context"
	"errors"
	"testing"

	"voxhold-backend/internal/testdb"
)

func TestChannelPolicyDeniesInaccessibleRestrictedChannel(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if _, err := db.Exec(`INSERT INTO channels(id,server_id,name,kind,position,created_by,access_restricted) VALUES(99,1,'secret-voice','voice',9,1,1)`); err != nil {
		t.Fatal(err)
	}

	repo := NewRepository(db)
	if _, err := repo.ChannelPolicy(ctx, 1, 99, 1); err != nil {
		t.Fatalf("authorized user denied: %v", err)
	}
	if _, err := repo.ChannelPolicy(ctx, 1, 99, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unauthorized user got %v, want ErrNotFound", err)
	}
}
