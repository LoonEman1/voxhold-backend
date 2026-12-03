package antiabuse

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProtectHTTPFakeBearerDoesNotEvictOrBypassIPBuckets(t *testing.T) {
	config := DefaultConfig()
	config.HTTPRequestsPerSecond = 1
	config.HTTPBurst = 2
	config.IPMultiplier = 4
	config.MaxRateEntries = 8
	guard := New(config)

	handler := guard.ProtectHTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// Flood fake Bearer tokens from one IP; they must not evict anonymous/auth IP buckets
	// or raise the anonymous IP burst above config.HTTPBurst (2).
	for i := 0; i < 32; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/instance", nil)
		req.RemoteAddr = "198.51.100.10:1234"
		req.Header.Set("Authorization", fmt.Sprintf("Bearer fake-%d", i))
		handler.ServeHTTP(rec, req)
	}

	// Unauthenticated requests from that same IP must still only get HTTPBurst=2, not 4x=8.
	okCount := 0
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/instance", nil)
		req.RemoteAddr = "198.51.100.10:1234"
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusNoContent {
			okCount++
		}
	}
	if okCount != 2 {
		t.Fatalf("anonymous IP burst = %d, want 2", okCount)
	}
}
