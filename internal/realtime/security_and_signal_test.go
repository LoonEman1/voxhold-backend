package realtime

import (
	"testing"
	"time"
)

func TestSendToConnectionOverflowDoesNotDeadlock(t *testing.T) {
	hub := NewHub()
	defer hub.Close()
	client := NewClient(1, "token", []int64{10})
	if !hub.Register(client) {
		t.Fatal("register failed")
	}
	drainOutgoingEvents(client)
	for i := 0; i < outgoingBufferSize; i++ {
		if !client.Send(OutgoingEvent{Type: EventVoiceICECandidate}) {
			t.Fatalf("expected enqueue %d to succeed", i)
		}
	}

	done := make(chan bool, 1)
	go func() {
		done <- hub.SendToConnection(client.ConnectionID(), OutgoingEvent{Type: EventVoiceICECandidate})
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("expected overflow SendToConnection to return false")
		}
	case <-time.After(time.Second):
		t.Fatal("SendToConnection blocked on overflow")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-client.Done():
			return
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Fatal("overflowed client was not disconnected asynchronously")
}

func TestHubRevokeUserDisconnectsActiveClientsImmediately(t *testing.T) {
	hub := NewHub()
	defer hub.Close()
	first := NewClient(42, "tok-1", []int64{10})
	second := NewClient(42, "tok-2", []int64{10})
	other := NewClient(99, "tok-3", []int64{10})
	if !hub.Register(first) || !hub.Register(second) || !hub.Register(other) {
		t.Fatal("register failed")
	}

	hub.RevokeUser(42, "account banned")

	for _, c := range []*Client{first, second} {
		select {
		case <-c.Done():
		default:
			t.Fatal("banned user's client stayed connected")
		}
	}
	select {
	case <-other.Done():
		t.Fatal("unrelated user was disconnected")
	default:
	}
}

func TestPriorityQueueCoalescesVoiceStateAndStreamUpdated(t *testing.T) {
	client := NewClient(1, "session", nil)
	for i := 0; i < 200; i++ {
		ok := client.Send(OutgoingEvent{
			Type: EventVoiceStateUpdated,
			Data: VoiceParticipantData{ConnectionID: "c1", UserID: 1, SelfMute: i%2 == 0},
		})
		if !ok {
			t.Fatalf("voice.state_updated coalescing failed at %d", i)
		}
		ok = client.Send(OutgoingEvent{
			Type: EventStreamUpdated,
			Data: StreamData{PublisherConnectionID: "pub-1", ViewerCount: i},
		})
		if !ok {
			t.Fatalf("stream.updated coalescing failed at %d", i)
		}
	}
	stats := client.QueueStats()
	if stats.MediaPending != 2 {
		t.Fatalf("MediaPending = %d, want 2", stats.MediaPending)
	}
	first := nextOutgoingEvent(t, client)
	second := nextOutgoingEvent(t, client)
	if first.Type != EventVoiceStateUpdated || first.Data.(VoiceParticipantData).SelfMute {
		t.Fatalf("unexpected voice state event: %+v", first)
	}
	if second.Type != EventStreamUpdated || second.Data.(StreamData).ViewerCount != 199 {
		t.Fatalf("unexpected stream updated event: %+v", second)
	}
}
