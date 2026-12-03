package stream

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func newRelayTestManager(t *testing.T, sink SignalSink) *Manager {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	manager, err := NewManager(Config{
		UDPPort:             port,
		MaxViewers:          4,
		MaxVideoBitrateKbps: 12000,
		MaxAudioBitrateKbps: 320,
	}, sink)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

type blockingTrackWriter struct {
	gate chan struct{}
}

func (w *blockingTrackWriter) WriteRTP(*rtp.Header, []byte) (int, error) {
	<-w.gate
	return 1, nil
}
func (*blockingTrackWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestRelayTrackSlowViewerDoesNotBlockHealthyViewer(t *testing.T) {
	track := newRelayTrack(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: 90000, SDPFmtpLine: "profile-id=2"},
		"video", "stream", legacySDRRendition(CodecVP9),
	)
	var drops atomic.Int32
	track.onDrop = func() { drops.Add(1) }

	gate := make(chan struct{})
	slow := &blockingTrackWriter{gate: gate}
	healthy := &captureTrackWriter{written: make(chan struct{}, 256)}
	if _, err := track.Bind(newTestTrackLocalContext("slow", 10, 96, 0, slow)); err != nil {
		t.Fatal(err)
	}
	if _, err := track.Bind(newTestTrackLocalContext("healthy", 20, 96, 0, healthy)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(gate)
		track.Close()
	})

	drainHealthy := func(count int) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for i := 0; i < count; i++ {
			select {
			case <-healthy.written:
			case <-deadline:
				t.Fatalf("healthy viewer received %d/%d packets", i, count)
			}
		}
	}

	// Send two batches of 100 (<128 per-binding queue capacity), draining healthy
	// between batches so scheduler delays under -race cannot overflow healthy.
	// Meanwhile slow stays blocked in <-w.gate across both batches (>128 total),
	// guaranteeing slow viewer drops.
	start := time.Now()
	for seq := uint16(1); seq <= 100; seq++ {
		if err := track.WriteRTP(&rtp.Packet{
			Header:  rtp.Header{Version: 2, SequenceNumber: seq, SSRC: 1, PayloadType: 96},
			Payload: []byte{1, 2, 3},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("WriteRTP batch 1 blocked behind slow viewer: %v", elapsed)
	}
	drainHealthy(100)

	start = time.Now()
	for seq := uint16(101); seq <= 200; seq++ {
		if err := track.WriteRTP(&rtp.Packet{
			Header:  rtp.Header{Version: 2, SequenceNumber: seq, SSRC: 1, PayloadType: 96},
			Payload: []byte{1, 2, 3},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("WriteRTP batch 2 blocked behind slow viewer: %v", elapsed)
	}
	if drops.Load() == 0 {
		t.Fatal("expected slow viewer queue drops")
	}
	drainHealthy(100)
}

func TestStreamSessionIgnoresStaleDisconnectedAfterConnected(t *testing.T) {
	sink := &testSink{}
	manager := newRelayTestManager(t, sink)

	peer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	connectionID := "stale-state-test"
	if err := manager.Start(connectionID, 1, 10, 100, CodecVP8, false); err != nil {
		t.Fatal(err)
	}
	acceptTestOffer(t, manager, peer, connectionID, sink.offer(connectionID))

	value := manager.session(connectionID)
	if value == nil {
		t.Fatal("missing session")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && value.peer.ConnectionState() != webrtc.PeerConnectionStateConnected {
		time.Sleep(10 * time.Millisecond)
	}
	if value.peer.ConnectionState() != webrtc.PeerConnectionStateConnected {
		t.Fatalf("peer did not connect: %v", value.peer.ConnectionState())
	}

	// Simulate an out-of-order Disconnected callback arriving after Connected.
	value.handleConnectionState(webrtc.PeerConnectionStateDisconnected)
	if value.recoveryActive.Load() {
		t.Fatal("stale Disconnected callback started recovery while peer is Connected")
	}
}

func TestStreamRestartICERollbacksStaleLocalOffer(t *testing.T) {
	sink := &testSink{}
	manager := newRelayTestManager(t, sink)
	peer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	connectionID := "rollback-test"
	if err := manager.Start(connectionID, 1, 10, 100, CodecVP8, false); err != nil {
		t.Fatal(err)
	}
	initialOffer := sink.offer(connectionID)
	acceptTestOffer(t, manager, peer, connectionID, initialOffer)
	initialUfrag := iceUfrag(initialOffer)
	if initialUfrag == "" {
		t.Fatal("missing initial ufrag")
	}
	value := manager.session(connectionID)
	if value == nil {
		t.Fatal("missing session")
	}
	// Retry #1 enters HaveLocalOffer and sends an ICE-restart offer whose answer is lost.
	if err := value.restartICE(); err != nil {
		t.Fatalf("first restartICE failed: %v", err)
	}
	firstRestartOffer := sink.offer(connectionID)
	firstRestartUfrag := iceUfrag(firstRestartOffer)
	if firstRestartUfrag == "" || firstRestartUfrag == initialUfrag {
		t.Fatalf("first ICE restart did not change ufrag: before=%q after=%q", initialUfrag, firstRestartUfrag)
	}

	// Simulate unanswered offer timing out before retry #2.
	value.negotiationMu.Lock()
	value.offerStarted = time.Now().Add(-5 * time.Second)
	value.negotiationMu.Unlock()

	sink.mu.Lock()
	delete(sink.offers, connectionID)
	sink.mu.Unlock()

	if err := value.restartICE(); err != nil {
		t.Fatalf("restartICE after stale offer failed: %v", err)
	}
	secondRestartOffer := sink.offer(connectionID)
	if secondRestartOffer == "" {
		t.Fatal("expected retry #2 to resend an ICE-restart offer after rolling back stale HaveLocalOffer")
	}
	if secondUfrag := iceUfrag(secondRestartOffer); secondUfrag == "" || secondUfrag == initialUfrag {
		t.Fatalf("expected ICE ufrag distinct from initial after rollback: initial=%q retry2=%q", initialUfrag, secondUfrag)
	}
	acceptTestOffer(t, manager, peer, connectionID, secondRestartOffer)
	if got := value.peer.SignalingState(); got != webrtc.SignalingStateStable {
		t.Fatalf("SignalingState after accepting retry #2 = %v, want stable", got)
	}
}
