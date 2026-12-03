package voice

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"voxhold-backend/internal/mediahandshake"
	"voxhold-backend/internal/safego"
	"voxhold-backend/internal/telemetry"
	"voxhold-backend/internal/webrtcrecovery"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type session struct {
	onFailure  func(string)
	onRecovery func(bool)
	manager    *Manager
	room       *room
	peer       *webrtc.PeerConnection

	connectionID string
	userID       int64
	serverID     int64
	channelID    int64

	selfMute        atomic.Bool
	selfDeaf        atomic.Bool
	closed          atomic.Bool
	audioBitrate    *audioBitrateLimiter
	videoBitrate    *audioBitrateLimiter
	keyframeMu      sync.Mutex
	lastKeyframeAt  time.Time
	keyframePending bool
	keyframeTimer   *time.Timer

	negotiationMu      sync.Mutex
	offerStarted       time.Time
	negotiationPending bool
	iceRestartPending  bool
	pendingCandidates  []ICECandidate
	closeOnce          sync.Once
	handshake          *mediahandshake.Deadline
	recovery           *webrtcrecovery.Controller
	connectionStateMu  sync.Mutex
}

func newSession(
	manager *Manager,
	voiceRoom *room,
	peer *webrtc.PeerConnection,
	connectionID string,
	userID int64,
	serverID int64,
	channelID int64,
	selfMute bool,
	selfDeaf bool,
) *session {
	value := &session{
		manager:      manager,
		room:         voiceRoom,
		peer:         peer,
		connectionID: connectionID,
		userID:       userID,
		serverID:     serverID,
		channelID:    channelID,
		audioBitrate: newAudioBitrateLimiter(
			manager.maxAudioBitrateKbps,
		),
		videoBitrate: newAudioBitrateLimiter(4000),
		recovery: webrtcrecovery.New(
			webrtcrecovery.Policy{
				InitialDelay: 750 * time.Millisecond,
				RetryDelay:   4 * time.Second,
				MaxAttempts:  7,
			},
		),
	}

	// Capture the logical join now; failures from this PeerConnection must
	// never tear down a later join on the same WebSocket connection.
	value.onFailure = func(reason string) { manager.sink.CloseVoice(connectionID, reason) }
	if sink, ok := manager.sink.(interface{ SessionFailureHandler(string) func(string) }); ok {
		value.onFailure = sink.SessionFailureHandler(connectionID)
	}
	if sink, ok := manager.sink.(interface{ SessionRecoveryHandler(string) func(bool) }); ok {
		value.onRecovery = sink.SessionRecoveryHandler(connectionID)
	}
	value.selfMute.Store(selfMute)
	value.selfDeaf.Store(selfDeaf)

	value.handshake = mediahandshake.New(func(reason string) { manager.failSession(value, reason) })
	return value
}

func (s *session) installCallbacks() {
	s.peer.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		safego.Run("voice/onICECandidate", func() {
			if candidate == nil || s.closed.Load() {
				return
			}

			value := candidate.ToJSON()
			if !s.manager.sink.SendICECandidate(
				s.connectionID,
				ICECandidate{
					Candidate:        value.Candidate,
					SDPMid:           value.SDPMid,
					SDPMLineIndex:    value.SDPMLineIndex,
					UsernameFragment: value.UsernameFragment,
				},
			) {
				s.scheduleFail("WebRTC signaling connection was lost")
			}
		})
	})

	s.peer.OnConnectionStateChange(
		func(state webrtc.PeerConnectionState) {
			// A panic inside the state handler would otherwise escape into
			// Pion's callback goroutine and take down the whole process;
			// contain it and fail only this damaged session.
			safego.GuardedRun("voice/onConnectionStateChange", func() {
				s.handleConnectionState(state)
			}, func() {
				s.scheduleFail("internal error in connection state handler")
			})
		},
	)

	s.peer.OnTrack(
		func(
			remote *webrtc.TrackRemote,
			_ *webrtc.RTPReceiver,
		) {
			safego.GuardedRun("voice/onTrack", func() {
				if remote.Kind() == webrtc.RTPCodecTypeVideo {
					s.forwardVideo(remote)
					return
				}
				if remote.Kind() != webrtc.RTPCodecTypeAudio {
					return
				}

				s.forwardAudio(remote)
			}, func() {
				s.scheduleFail("internal error while forwarding audio")
			})
		},
	)
}

// scheduleFail tears the session down behind a panic boundary so a failure
// path can never itself crash the process.
func (s *session) scheduleFail(reason string) {
	safego.Go("voice/failSession", func() {
		s.manager.failSession(s, reason)
	})
}

func (s *session) setState(
	selfMute bool,
	selfDeaf bool,
) bool {
	s.selfMute.Store(selfMute)
	return s.selfDeaf.Swap(selfDeaf) != selfDeaf
}

func (s *session) forwardAudio(
	remote *webrtc.TrackRemote,
) {
	if s.closed.Load() {
		return
	}

	trackID := "audio-" + s.connectionID
	streamID := "voice-" + strconv.FormatInt(
		s.channelID,
		10,
	)

	local, err := webrtc.NewTrackLocalStaticRTP(
		remote.Codec().RTPCodecCapability,
		trackID,
		streamID,
	)
	if err != nil {
		s.manager.failSession(
			s,
			"failed to create outgoing audio track",
		)
		return
	}

	if !s.room.addTrack(
		roomTrack{
			ownerConnectionID: s.connectionID,
			track:             local,
		},
	) {
		return
	}

	safego.Go("voice/synchronizeSessions", s.room.synchronizeSessions)

	defer func() {
		if s.room.removeTrack(trackID, s.connectionID, local) {
			safego.Go("voice/synchronizeSessions", s.room.synchronizeSessions)
		}
	}()

	// Pion interceptor v0.1.49 NACK uses PacketFactoryCopy: NewPacket clones
	// the header and copies payload before WriteRTP returns. Static RTP writes
	// are synchronous, so the receive buffer can be reused after each write.
	buffer := make([]byte, 1500)
	var packet rtp.Packet
	for {
		n, _, err := remote.Read(buffer)
		if err != nil {
			return
		}
		packet = rtp.Packet{}
		if err := packet.Unmarshal(buffer[:n]); err != nil {
			continue
		}

		if !s.audioBitrate.allow(len(packet.Payload)) {
			s.scheduleFail("audio bitrate limit exceeded")
			return
		}

		if s.selfMute.Load() {
			continue
		}

		packet.Extension = false
		packet.Extensions = nil

		// TrackLocalStaticRTP still delivers the packet to every other
		// listener when one binding fails (closed DTLS, transient ENOBUFS).
		// Leaving the loop would silence this speaker for the whole channel,
		// so only a failed read from the speaker stops forwarding.
		_ = telemetry.Forward(telemetry.VoiceRTP, func() error { return local.WriteRTP(&packet) })
	}
}

func (s *session) synchronizeTracks(forceOffer bool) error {
	s.negotiationMu.Lock()
	if s.closed.Load() {
		s.negotiationMu.Unlock()
		return nil
	}
	tracks := s.room.trackSnapshot()

	desired := make(map[string]roomTrack, len(tracks))
	for trackID, track := range tracks {
		if track.ownerConnectionID != s.connectionID && (!s.selfDeaf.Load() || track.track.Kind() == webrtc.RTPCodecTypeVideo) {
			desired[trackID] = track
		}
	}

	changed := false
	existing := make(map[string]struct{})

	for _, sender := range s.peer.GetSenders() {
		track := sender.Track()
		if track == nil {
			continue
		}

		trackID := track.ID()
		if _, exists := desired[trackID]; !exists {
			if err := s.peer.RemoveTrack(sender); err != nil {
				s.negotiationMu.Unlock()
				return fmt.Errorf(
					"remove outgoing audio track: %w",
					err,
				)
			}
			changed = true
			continue
		}

		existing[trackID] = struct{}{}
	}

	for trackID, track := range desired {
		if _, exists := existing[trackID]; exists {
			continue
		}

		sender, err := s.peer.AddTrack(track.track)
		if err != nil {
			s.negotiationMu.Unlock()
			return fmt.Errorf(
				"add outgoing audio track: %w",
				err,
			)
		}

		changed = true
		if track.requestKeyframe != nil {
			safego.Go("voice/drainRTCP", func() {
				drainMediaRTCP(sender, track.requestKeyframe)
			})
		} else {
			safego.Go("voice/drainRTCP", func() {
				drainRTCP(sender)
			})
		}
	}

	if !changed && !forceOffer && !s.negotiationPending && !s.iceRestartPending {
		s.negotiationMu.Unlock()
		return nil
	}

	if s.peer.SignalingState() != webrtc.SignalingStateStable {
		s.negotiationPending = true
		s.negotiationMu.Unlock()
		return nil
	}

	sdp, err := s.createOfferLocked(s.iceRestartPending)
	s.negotiationMu.Unlock()
	if err != nil {
		return err
	}
	s.sendOffer(sdp)
	return nil
}

func (s *session) createOfferLocked(restartICE bool) (string, error) {
	var options *webrtc.OfferOptions
	if restartICE {
		options = &webrtc.OfferOptions{ICERestart: true}
	}
	offer, err := s.peer.CreateOffer(options)
	if err == nil {
		err = s.peer.SetLocalDescription(offer)
	}
	if err != nil {
		return "", fmt.Errorf("create WebRTC offer: %w", err)
	}

	s.negotiationPending = false
	s.iceRestartPending = false
	s.offerStarted = time.Now()
	s.handshake.Offer()
	return offer.SDP, nil
}

func (s *session) sendOffer(sdp string) {
	sdp = withVideoBandwidth(sdp, 4000)
	if !s.manager.sink.SendOffer(
		s.connectionID,
		sdp,
	) {
		s.scheduleFail("WebRTC signaling connection was lost")
	}
}

func withVideoBandwidth(sdp string, kbps int) string {
	if kbps <= 0 || sdp == "" {
		return sdp
	}
	eol := "\r\n"
	if !strings.Contains(sdp, eol) {
		eol = "\n"
	}
	lines := strings.Split(sdp, eol)
	result := make([]string, 0, len(lines)+4)
	bandwidth := "b=AS:" + strconv.Itoa(kbps)
	inVideo := false
	inserted := false
	for index, line := range lines {
		if strings.HasPrefix(line, "m=") {
			inVideo = strings.HasPrefix(line, "m=video ")
			inserted = false
			result = append(result, line)
			continue
		}
		if inVideo {
			if strings.HasPrefix(line, "b=") {
				continue
			}
			last := index == len(lines)-1 && line == ""
			if !inserted && (last || (!strings.HasPrefix(line, "i=") && !strings.HasPrefix(line, "c="))) {
				result = append(result, bandwidth)
				inserted = true
			}
		}
		result = append(result, line)
	}
	return strings.Join(result, eol)
}

func (s *session) acceptAnswer(sdp string) error {
	if sdp == "" {
		return errors.New("WebRTC answer SDP is required")
	}

	s.negotiationMu.Lock()
	if s.closed.Load() {
		s.negotiationMu.Unlock()
		return ErrSessionNotFound
	}

	err := s.peer.SetRemoteDescription(
		webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  sdp,
		},
	)
	pending := s.negotiationPending
	restartPending := s.iceRestartPending
	candidates := append(
		[]ICECandidate(nil),
		s.pendingCandidates...,
	)
	if err == nil {
		s.pendingCandidates = nil
		if !s.offerStarted.IsZero() {
			telemetry.Observe(telemetry.VoiceAnswer, time.Since(s.offerStarted), false)
			s.offerStarted = time.Time{}
		}
		s.handshake.Answer()
	}
	s.negotiationMu.Unlock()

	if err != nil {
		return err
	}

	for _, candidate := range candidates {
		_ = s.addICECandidate(candidate)
	}

	if pending || restartPending {
		return s.synchronizeTracks(false)
	}
	for _, track := range s.room.trackSnapshot() {
		if track.ownerConnectionID != s.connectionID && track.requestKeyframe != nil {
			track.requestKeyframe()
		}
	}

	return nil
}

func (s *session) addICECandidate(
	candidate ICECandidate,
) error {
	if candidate.Candidate == "" {
		return errors.New("ICE candidate is required")
	}

	s.negotiationMu.Lock()
	defer s.negotiationMu.Unlock()

	if s.closed.Load() {
		return ErrSessionNotFound
	}

	remote := s.peer.RemoteDescription()
	if remote == nil ||
		(s.peer.SignalingState() != webrtc.SignalingStateStable &&
			!candidateMatchesRemoteDescription(remote.SDP, candidate.UsernameFragment)) {
		if len(s.pendingCandidates) >= MaxPendingICECandidates {
			return ErrTooManyICECandidates
		}

		s.pendingCandidates = append(
			s.pendingCandidates,
			candidate,
		)
		return nil
	}
	if !candidateMatchesRemoteDescription(
		remote.SDP,
		candidate.UsernameFragment,
	) {
		return nil
	}

	return s.addICECandidateLocked(candidate)
}

func candidateMatchesRemoteDescription(
	sdp string,
	usernameFragment *string,
) bool {
	if usernameFragment == nil || strings.TrimSpace(*usernameFragment) == "" {
		return true
	}
	const prefix = "a=ice-ufrag:"
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) &&
			strings.TrimSpace(strings.TrimPrefix(line, prefix)) ==
				strings.TrimSpace(*usernameFragment) {

			return true
		}
	}
	return false
}

func (s *session) addICECandidateLocked(
	candidate ICECandidate,
) error {
	return s.peer.AddICECandidate(
		webrtc.ICECandidateInit{
			Candidate:        candidate.Candidate,
			SDPMid:           candidate.SDPMid,
			SDPMLineIndex:    candidate.SDPMLineIndex,
			UsernameFragment: candidate.UsernameFragment,
		},
	)
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.handshake.Stop()
		s.recovery.Stop()
		s.keyframeMu.Lock()
		if s.keyframeTimer != nil {
			s.keyframeTimer.Stop()
			s.keyframeTimer = nil
		}
		s.keyframePending = false
		s.keyframeMu.Unlock()
		_ = s.peer.Close()
	})
}

func (s *session) notifyRecovery(recovering bool) {
	if s.onRecovery == nil {
		return
	}
	fn := s.onRecovery
	safego.Go("voice/onRecovery", func() {
		fn(recovering)
	})
}

func (s *session) handleConnectionState(
	state webrtc.PeerConnectionState,
) {
	s.connectionStateMu.Lock()
	defer s.connectionStateMu.Unlock()
	if s.closed.Load() || s.peer.ConnectionState() != state {
		return
	}
	switch state {
	case webrtc.PeerConnectionStateConnected:
		s.handshake.Stop()
		s.recovery.Stop()
		s.notifyRecovery(false)
		for _, track := range s.room.trackSnapshot() {
			if track.ownerConnectionID != s.connectionID && track.requestKeyframe != nil {
				track.requestKeyframe()
			}
		}

	case webrtc.PeerConnectionStateDisconnected:
		s.startRecovery(false)
		s.notifyRecovery(true)

	case webrtc.PeerConnectionStateFailed:
		s.startRecovery(true)
		s.notifyRecovery(true)

	case webrtc.PeerConnectionStateClosed:
		if !s.closed.Load() {
			s.scheduleFail("WebRTC connection closed")
		}

	default:
	}
}

func (s *session) startRecovery(immediate bool) {
	if s.closed.Load() {
		return
	}
	s.recovery.Start(
		immediate,
		s.restartICE,
		func() {
			if s.closed.Load() ||
				s.peer.ConnectionState() == webrtc.PeerConnectionStateConnected {

				return
			}
			s.manager.failSession(
				s,
				"WebRTC recovery exhausted",
			)
		},
	)
}

func (s *session) restartICE() error {
	s.negotiationMu.Lock()
	if s.closed.Load() {
		s.negotiationMu.Unlock()
		return ErrSessionNotFound
	}
	if s.peer.SignalingState() == webrtc.SignalingStateHaveLocalOffer &&
		!s.offerStarted.IsZero() &&
		time.Since(s.offerStarted) >= 3*time.Second {
		if pending := s.peer.PendingLocalDescription(); pending != nil && pending.SDP != "" {
			if err := s.peer.SetLocalDescription(webrtc.SessionDescription{
				Type: webrtc.SDPTypeRollback,
				SDP:  pending.SDP,
			}); err != nil {
				// Pion v4 does not permit SDPTypeRollback from HaveLocalOffer;
				// re-transmit the pending local offer so lost offers/answers recover.
				sdp := pending.SDP
				s.offerStarted = time.Now()
				s.handshake.Offer()
				s.negotiationMu.Unlock()
				s.sendOffer(sdp)
				return nil
			}
		}
	}
	if s.peer.SignalingState() != webrtc.SignalingStateStable {
		s.iceRestartPending = true
		s.negotiationPending = true
		s.negotiationMu.Unlock()
		return nil
	}
	sdp, err := s.createOfferLocked(true)
	s.negotiationMu.Unlock()
	if err != nil {
		return err
	}
	s.sendOffer(sdp)
	return nil
}

func drainRTCP(sender *webrtc.RTPSender) {
	buffer := make([]byte, 1500)

	for {
		if _, _, err := sender.Read(buffer); err != nil {
			return
		}
	}
}

func drainMediaRTCP(sender *webrtc.RTPSender, requestKeyframe func()) {
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		if requestKeyframe == nil {
			continue
		}
		for _, packet := range packets {
			switch packet.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				requestKeyframe()
			}
		}
	}
}

// One bounded VP8 camera track accompanies each microphone. Screen media
// retains its independent stream session and publisher/viewer limits.
func (s *session) forwardVideo(remote *webrtc.TrackRemote) {
	if s.closed.Load() || remote.Codec().MimeType != webrtc.MimeTypeVP8 {
		return
	}
	trackID := "camera-" + s.connectionID
	local, err := webrtc.NewTrackLocalStaticRTP(remote.Codec().RTPCodecCapability, trackID, "camera-"+strconv.FormatInt(s.channelID, 10))
	if err != nil {
		s.scheduleFail("failed to create webcam track")
		return
	}
	ssrc := uint32(remote.SSRC())
	writePLI := func() {
		if s.closed.Load() {
			return
		}
		_ = s.peer.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
	}
	request := func() {
		if s.closed.Load() {
			return
		}
		const interval = 500 * time.Millisecond
		s.keyframeMu.Lock()
		if wait := interval - time.Since(s.lastKeyframeAt); wait > 0 {
			if !s.keyframePending {
				s.keyframePending = true
				s.keyframeTimer = time.AfterFunc(wait, func() {
					safego.Run("voice/flushWebcamPLI", func() {
						s.keyframeMu.Lock()
						if !s.keyframePending || s.closed.Load() {
							s.keyframeMu.Unlock()
							return
						}
						s.keyframePending = false
						s.lastKeyframeAt = time.Now()
						s.keyframeMu.Unlock()
						writePLI()
					})
				})
			}
			s.keyframeMu.Unlock()
			return
		}
		s.lastKeyframeAt = time.Now()
		s.keyframeMu.Unlock()
		writePLI()
	}
	if !s.room.addTrack(roomTrack{ownerConnectionID: s.connectionID, track: local, requestKeyframe: request}) {
		return
	}
	safego.Go("voice/synchronizeSessions", s.room.synchronizeSessions)
	defer func() {
		if s.room.removeTrack(trackID, s.connectionID, local) {
			safego.Go("voice/synchronizeSessions", s.room.synchronizeSessions)
		}
	}()
	buffer := make([]byte, 1500)
	var packet rtp.Packet
	for {
		n, _, err := remote.Read(buffer)
		if err != nil {
			return
		}
		packet = rtp.Packet{}
		if packet.Unmarshal(buffer[:n]) != nil {
			continue
		}
		if !s.videoBitrate.allow(len(packet.Payload)) {
			// Cap webcam bursts by dropping excess frames instead of terminating voice audio.
			continue
		}
		packet.Extension = false
		packet.Extensions = nil
		_ = local.WriteRTP(&packet)
	}
}
