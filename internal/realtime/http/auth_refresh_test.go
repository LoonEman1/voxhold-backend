package realtimehttp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"voxhold-backend/internal/account"
	"voxhold-backend/internal/realtime"
)

func TestAuthRefreshUpdatesSessionTokenWithoutDisconnecting(t *testing.T) {
	hub := realtime.NewHub()
	defer hub.Close()
	client := realtime.NewClient(7, "old-token", []int64{1})
	if !hub.Register(client) {
		t.Fatal("register failed")
	}

	h := &Handler{
		hub: hub,
		authenticator: heartbeatAuth(func(_ context.Context, token string) (int64, error) {
			if token == "new-token" {
				return 7, nil
			}
			return 0, account.ErrUnauthorized
		}),
	}

	ref := &sessionTokenRef{token: "old-token"}
	payload, _ := json.Marshal(realtime.AuthenticateData{Token: "new-token"})
	err := h.refreshSessionToken(context.Background(), client, realtime.IncomingEvent{
		RequestID: "r-1",
		Type:      realtime.EventAuthRefresh,
		Data:      payload,
	}, ref)
	if err != nil {
		t.Fatalf("refreshSessionToken returned error: %v", err)
	}
	if got := ref.get(); got != "new-token" {
		t.Fatalf("tokenRef = %q, want new-token", got)
	}

	var refreshed bool
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		ev, ok := client.PopOutgoing()
		if !ok {
			break
		}
		if ev.Type == realtime.EventAuthRefreshed && ev.RequestID == "r-1" {
			refreshed = true
			break
		}
	}
	if !refreshed {
		t.Fatal("expected auth.refreshed acknowledgement")
	}

	// Old token revocation should no longer kill the client after refresh.
	hub.RevokeSession("old-token")
	select {
	case <-client.Done():
		t.Fatal("revoking old token disconnected refreshed client")
	default:
	}

	// New token revocation must immediately close the client.
	hub.RevokeSession("new-token")
	select {
	case <-client.Done():
	default:
		t.Fatal("revoking new token did not disconnect refreshed client")
	}
}
