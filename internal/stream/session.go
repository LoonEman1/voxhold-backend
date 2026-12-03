package stream

import (
	"errors"
	"fmt"
	"log"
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

const colorSpaceRTPHeaderExtensionURI = "http://www.webrtc.org/experiments/rtp-hdrext/color-space"

var (
	streamRecoveryStartedTotal   atomic.Uint64
	streamRecoverySucceededTotal atomic.Uint64
	streamRecoveryExhaustedTotal atomic.Uint64
)

type pooledRTP struct {
	header  rtp.Header
	bufPtr  *[]byte
	payload []byte
	refs    atomic.Int32
}

var (
	pooledRTPPool = sync.Pool{
		New: func() any { return &pooledRTP{} },
	}
	rtpPayloadPool = sync.Pool{
		New: func() any {
			buf := make([]byte, 0, 1500)
			return &buf
		},
	}
)

func acquirePooledRTP(header rtp.Header, payload []byte, refs int32) *pooledRTP {
	bufPtr := rtpPayloadPool.Get().(*[]byte)
	buf := *bufPtr
	if cap(buf) < len(payload) {
		buf = make([]byte, len(payload))
	} else {
		buf = buf[:len(payload)]
	}
	copy(buf, payload)
	*bufPtr = buf

	packet := pooledRTPPool.Get().(*pooledRTP)
	packet.header = header
	packet.header.Extension = false
	packet.header.ExtensionProfile = 0
	packet.header.Extensions = nil
	packet.bufPtr = bufPtr
	packet.payload = buf
	packet.refs.Store(refs)
	return packet
}

func (p *pooledRTP) release() {
	if p.refs.Add(-1) != 0 {
		return
	}
	if p.bufPtr != nil {
		*p.bufPtr = (*p.bufPtr)[:0]
		rtpPayloadPool.Put(p.bufPtr)
		p.bufPtr = nil
	}
	p.payload = nil
	p.header = rtp.Header{}
	pooledRTPPool.Put(p)
}

type relayStopper struct {
	done      chan struct{}
	exited    chan struct{}
	closeOnce sync.Once
}

type relayBinding struct {
	id                    string
	ssrc                  webrtc.SSRC
	payloadType           webrtc.PayloadType
	writeStream           webrtc.TrackLocalWriter
	colorSpaceExtensionID uint8
	colorProfile          uint16
	colorExt              []rtp.Extension
	queue                 chan *pooledRTP
	stopper               *relayStopper
	onDrop                func()
}

func (b *relayBinding) run() {
	defer close(b.stopper.exited)
	for {
		select {
		case <-b.stopper.done:
			b.drain()
			return
		case pkt := <-b.queue:
			b.writePacket(pkt)
		}
	}
}

func (b *relayBinding) drain() {
	for {
		select {
		case pkt := <-b.queue:
			pkt.release()
		default:
			return
		}
	}
}

func (b *relayBinding) writePacket(pkt *pooledRTP) {
	defer pkt.release()
	header := pkt.header
	header.SSRC = uint32(b.ssrc)
	header.PayloadType = uint8(b.payloadType)
	if header.Marker && len(b.colorExt) != 0 {
		header.Extension = true
		header.ExtensionProfile = b.colorProfile
		header.Extensions = b.colorExt
	}
	_, _ = b.writeStream.WriteRTP(&header, pkt.payload)
}

func (b *relayBinding) stop() {
	b.stopper.closeOnce.Do(func() {
		close(b.stopper.done)
	})
	<-b.stopper.exited
}

// relayTrack deliberately rebuilds outbound RTP headers per PeerConnection.
// Incoming extension IDs are scoped to the publisher SDP and must never be
// copied into a viewer SDP where the same URI may use a different ID.
type relayTrack struct {
	mu         sync.RWMutex
	bindings   []relayBinding
	activeList []*relayBinding
	active     atomic.Pointer[[]*relayBinding]
	closed     bool
	codec      webrtc.RTPCodecCapability
	id         string
	streamID   string
	colorData  []byte
	onDrop     func()
}

func newRelayTrack(
	codec webrtc.RTPCodecCapability,
	id string,
	streamID string,
	rendition Rendition,
) *relayTrack {
	track := &relayTrack{
		codec: codec, id: id, streamID: streamID,
		colorData: colorSpaceExtensionData(rendition),
	}
	var empty []*relayBinding
	track.active.Store(&empty)
	return track
}

func (t *relayTrack) Bind(context webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	for _, codec := range context.CodecParameters() {
		if !relayCodecCompatible(codec.RTPCodecCapability, t.codec) {
			continue
		}
		var colorSpaceExtensionID uint8
		for _, extension := range context.HeaderExtensions() {
			if extension.ID > 0 && extension.ID <= 255 &&
				strings.EqualFold(extension.URI, colorSpaceRTPHeaderExtensionURI) {

				colorSpaceExtensionID = uint8(extension.ID)
				break
			}
		}
		var colorProfile uint16
		var colorExt []rtp.Extension
		if colorSpaceExtensionID != 0 && len(t.colorData) != 0 {
			var probe rtp.Header
			if probe.SetExtension(colorSpaceExtensionID, t.colorData) == nil {
				colorProfile = probe.ExtensionProfile
				colorExt = probe.Extensions
			}
		}
		queueSize := 128
		if t.Kind() == webrtc.RTPCodecTypeAudio {
			queueSize = 32
		}
		binding := &relayBinding{
			id:                    context.ID(),
			ssrc:                  context.SSRC(),
			payloadType:           codec.PayloadType,
			writeStream:           context.WriteStream(),
			colorSpaceExtensionID: colorSpaceExtensionID,
			colorProfile:          colorProfile,
			colorExt:              colorExt,
			queue:                 make(chan *pooledRTP, queueSize),
			stopper: &relayStopper{
				done:   make(chan struct{}),
				exited: make(chan struct{}),
			},
			onDrop: t.onDrop,
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return webrtc.RTPCodecParameters{}, errors.New("relay track is closed")
		}
		t.activeList = append(t.activeList, binding)
		snapshot := make([]*relayBinding, len(t.activeList))
		copy(snapshot, t.activeList)
		t.active.Store(&snapshot)
		t.mu.Unlock()
		safego.Go("stream/relayWriter", binding.run)
		return codec, nil
	}
	return webrtc.RTPCodecParameters{}, fmt.Errorf("%w: %s", webrtc.ErrUnsupportedCodec, t.codec.MimeType)
}

// Compare RTP format configuration rather than serialized receiver limits.
// Firefox includes max-fs/max-fr for VP8/VP9, omits default VP9 profile 0,
// and orders H.264 parameters differently. Pion already negotiates receive
// limits; relay binding must keep the same codec/profile/packetization checks.
func relayCodecCompatible(a, b webrtc.RTPCodecCapability) bool {
	if !strings.EqualFold(a.MimeType, b.MimeType) || a.ClockRate != b.ClockRate || a.Channels != b.Channels {
		return false
	}
	if strings.EqualFold(a.MimeType, webrtc.MimeTypeAV1) {
		return codecFMTPParameter(a.SDPFmtpLine, "profile", "0") == codecFMTPParameter(b.SDPFmtpLine, "profile", "0")
	}
	if strings.EqualFold(a.MimeType, webrtc.MimeTypeVP8) {
		return true
	}
	if strings.EqualFold(a.MimeType, webrtc.MimeTypeVP9) {
		return codecFMTPParameter(a.SDPFmtpLine, "profile-id", "0") == codecFMTPParameter(b.SDPFmtpLine, "profile-id", "0")
	}
	if strings.EqualFold(a.MimeType, webrtc.MimeTypeH264) {
		if codecFMTPParameter(a.SDPFmtpLine, "packetization-mode", "0") != codecFMTPParameter(b.SDPFmtpLine, "packetization-mode", "0") {
			return false
		}
		first := codecFMTPParameter(a.SDPFmtpLine, "profile-level-id", "42e01f")
		second := codecFMTPParameter(b.SDPFmtpLine, "profile-level-id", "42e01f")
		if len(first) != 6 || len(second) != 6 {
			return false
		}
		if _, err := strconv.ParseUint(first, 16, 24); err != nil {
			return false
		}
		if _, err := strconv.ParseUint(second, 16, 24); err != nil {
			return false
		}
		// RFC 6184 8.2.2: profile and packetization are symmetric; level is
		// negotiated independently. Match profile bytes as Pion does.
		return strings.EqualFold(first[:4], second[:4])
	}
	// Opus FMTP describes receiver/encoder preferences, not different payload
	// formats. Firefox and Chromium serialize stereo/FEC/bitrate differently.
	if strings.EqualFold(a.MimeType, webrtc.MimeTypeOpus) {
		return true
	}
	return strings.EqualFold(a.SDPFmtpLine, b.SDPFmtpLine)
}

func codecFMTPParameter(fmtp, parameter, fallback string) string {
	for _, part := range strings.Split(fmtp, ";") {
		key, value, ok := strings.Cut(part, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), parameter) {
			return strings.TrimSpace(value)
		}
	}
	return fallback
}

func (t *relayTrack) Unbind(context webrtc.TrackLocalContext) error {
	t.mu.Lock()
	var removed *relayBinding
	for index := range t.activeList {
		if t.activeList[index].id == context.ID() {
			removed = t.activeList[index]
			t.activeList[index] = t.activeList[len(t.activeList)-1]
			t.activeList = t.activeList[:len(t.activeList)-1]
			snapshot := make([]*relayBinding, len(t.activeList))
			copy(snapshot, t.activeList)
			t.active.Store(&snapshot)
			t.mu.Unlock()
			removed.stop()
			return nil
		}
	}
	for index := range t.bindings {
		if t.bindings[index].id == context.ID() {
			t.bindings[index] = t.bindings[len(t.bindings)-1]
			t.bindings = t.bindings[:len(t.bindings)-1]
			t.mu.Unlock()
			return nil
		}
	}
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()
	return webrtc.ErrUnbindFailed
}

func (t *relayTrack) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	remaining := t.activeList
	t.activeList = nil
	var empty []*relayBinding
	t.active.Store(&empty)
	t.mu.Unlock()
	for _, binding := range remaining {
		binding.stop()
	}
}

func (t *relayTrack) ID() string                       { return t.id }
func (*relayTrack) RID() string                        { return "" }
func (t *relayTrack) StreamID() string                 { return t.streamID }
func (t *relayTrack) Kind() webrtc.RTPCodecType        { return codecType(t.codec.MimeType) }
func (t *relayTrack) Codec() webrtc.RTPCodecCapability { return t.codec }

func (t *relayTrack) WriteRTP(packet *rtp.Packet) error {
	if ptr := t.active.Load(); ptr != nil {
		bindings := *ptr
		if len(bindings) == 0 {
			return nil
		}
		pooled := acquirePooledRTP(packet.Header, packet.Payload, int32(len(bindings)))
		for _, binding := range bindings {
			select {
			case <-binding.stopper.done:
				pooled.release()
			case binding.queue <- pooled:
			default:
				pooled.release()
				if binding.onDrop != nil {
					binding.onDrop()
				}
			}
		}
		return nil
	}

	t.mu.RLock()
	defer t.mu.RUnlock()
	var result error
	for _, binding := range t.bindings {
		header := packet.Header
		header.SSRC = uint32(binding.ssrc)
		header.PayloadType = uint8(binding.payloadType)
		header.Extension = false
		header.ExtensionProfile = 0
		header.Extensions = nil
		if packet.Marker && binding.colorSpaceExtensionID != 0 && len(t.colorData) != 0 {
			if err := header.SetExtension(binding.colorSpaceExtensionID, t.colorData); err != nil {
				result = errors.Join(result, err)
				continue
			}
		}
		if _, err := binding.writeStream.WriteRTP(&header, packet.Payload); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func codecType(mimeType string) webrtc.RTPCodecType {
	if strings.HasPrefix(strings.ToLower(mimeType), "audio/") {
		return webrtc.RTPCodecTypeAudio
	}
	return webrtc.RTPCodecTypeVideo
}

func colorSpaceExtensionData(rendition Rendition) []byte {
	// H.273: BT.709=1, BT.2020=9, PQ=16, HLG=18. The fourth
	// byte declares limited range with unspecified chroma siting.
	switch rendition.DynamicRange {
	case "sdr":
		return []byte{1, 1, 1, 0x10}
	case "hdr10":
		return []byte{9, 16, 9, 0x10}
	case "hlg":
		return []byte{9, 18, 9, 0x10}
	default:
		return nil
	}
}

func codecMatchesRendition(
	capability webrtc.RTPCodecCapability,
	rendition Rendition,
) bool {
	if codecForMimeType(capability.MimeType) != rendition.Codec {
		return false
	}
	if rendition.Codec != CodecVP9 {
		return true
	}
	return codecFMTPParameter(capability.SDPFmtpLine, "profile-id", "0") == rendition.Profile
}

const (
	// publisherKeyFrameInterval bounds how often viewers' picture loss reports
	// reach the publisher. Every key frame is a large bitrate spike that blurs
	// the picture for all viewers, so a burst of joins or losses collapses into
	// one immediate PLI plus one trailing PLI.
	publisherKeyFrameInterval = 500 * time.Millisecond

	// The publisher's encoder is capped through b=AS in its offer; the ingest
	// guard only stops abusive publishers, so it tolerates key frame bursts and
	// NACK/RTX retransmissions on lossy uplinks instead of killing honest
	// streams that briefly exceed the nominal rate.
	ingestHeadroomPercent = 150
	ingestBurstSeconds    = 4
)

type keyframeGate struct {
	last    time.Time
	pending bool
	timer   *time.Timer
}

func ingestCeilingKbps(kbps int) int {
	return kbps * ingestHeadroomPercent / 100
}

type sessionRole uint8

const (
	sessionPublisher sessionRole = iota + 1
	sessionViewer
)

type session struct {
	onFailure func(string)
	manager   *Manager
	room      *room
	peer      *webrtc.PeerConnection

	connectionID string
	userID       int64
	serverID     int64
	channelID    int64
	role         sessionRole

	closed       atomic.Bool
	videoBitrate *bitrateLimiter
	audioBitrate *bitrateLimiter
	mediaMu      sync.RWMutex
	videoSSRC    map[string]uint32
	writeRTCP    func([]rtcp.Packet) error

	selectedRenditionID   string
	publisherTransceivers map[*webrtc.RTPTransceiver]string
	publisherMIDs         map[string]string

	// Viewer-initiated recovery cooldowns under one mutex. A rate limited
	// request is treated as successfully ignored, never as a failure.
	recoveryMu          sync.Mutex
	lastKeyframeRequest time.Time
	lastICERestart      time.Time

	keyframeCooldown time.Duration
	iceCooldown      time.Duration

	// Publisher-side PLI coalescing per rendition.
	keyframeMu       sync.Mutex
	keyframeInterval time.Duration
	keyframeGates    map[string]*keyframeGate

	negotiationMu      sync.Mutex
	offerStarted       time.Time
	negotiationPending bool
	iceRestartPending  bool
	pendingCandidates  []ICECandidate
	closeOnce          sync.Once
	connectionStateMu  sync.Mutex
	handshake          *mediahandshake.Deadline
	recovery           *webrtcrecovery.Controller
	recoveryActive     atomic.Bool
}

func newSession(
	manager *Manager,
	streamRoom *room,
	peer *webrtc.PeerConnection,
	connectionID string,
	userID int64,
	serverID int64,
	channelID int64,
	role sessionRole,
) *session {
	value := &session{
		manager:      manager,
		room:         streamRoom,
		peer:         peer,
		connectionID: connectionID,
		userID:       userID,
		serverID:     serverID,
		channelID:    channelID,
		role:         role,
		videoBitrate: newBitrateLimiter(
			ingestCeilingKbps(manager.maxVideoBitrateKbps),
			ingestBurstSeconds,
		),
		audioBitrate: newBitrateLimiter(
			ingestCeilingKbps(manager.maxStreamAudioBitrateKbps),
			ingestBurstSeconds,
		),
		keyframeCooldown: 2 * time.Second,
		iceCooldown:      10 * time.Second,
		keyframeInterval: publisherKeyFrameInterval,
		videoSSRC:        make(map[string]uint32),
		writeRTCP:        peer.WriteRTCP,
		publisherMIDs:    make(map[string]string),
		recovery: webrtcrecovery.New(
			webrtcrecovery.Policy{
				InitialDelay: 750 * time.Millisecond,
				RetryDelay:   4 * time.Second,
				MaxAttempts:  7,
			},
		),
	}
	value.onFailure = func(reason string) { manager.sink.CloseStream(connectionID, reason) }
	if sink, ok := manager.sink.(interface{ SessionFailureHandler(string) func(string) }); ok {
		value.onFailure = sink.SessionFailureHandler(connectionID)
	}
	value.handshake = mediahandshake.New(func(reason string) { manager.failSession(value, reason) })
	return value
}

func (s *session) installCallbacks() {
	s.peer.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		safego.Run("stream/onICECandidate", func() {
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
				s.scheduleFail("stream signaling connection was lost")
			}
		})
	})

	s.peer.OnConnectionStateChange(
		func(state webrtc.PeerConnectionState) {
			safego.GuardedRun("stream/onConnectionStateChange", func() {
				s.handleConnectionState(state)
			}, func() {
				s.scheduleFail("internal error in connection state handler")
			})
		},
	)

	if s.role == sessionPublisher {
		s.peer.OnTrack(
			func(
				remote *webrtc.TrackRemote,
				receiver *webrtc.RTPReceiver,
			) {
				safego.GuardedRun("stream/onTrack", func() {
					s.forwardTrack(remote, receiver)
				}, func() {
					s.scheduleFail("internal error while forwarding stream track")
				})
			},
		)
	}
}

// scheduleFail tears the session down behind a panic boundary so a failure
// path can never itself crash the process.
func (s *session) scheduleFail(reason string) {
	safego.Go("stream/failSession", func() {
		s.manager.failSession(s, reason)
	})
}

func (s *session) forwardTrack(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	if s.closed.Load() ||
		(remote.Kind() != webrtc.RTPCodecTypeVideo &&
			remote.Kind() != webrtc.RTPCodecTypeAudio) {

		return
	}
	key := roomTrackKey{kind: remote.Kind()}
	rendition := Rendition{}
	if remote.Kind() == webrtc.RTPCodecTypeVideo {
		transceiver := receiver.RTPTransceiver()
		mid := ""
		if transceiver != nil {
			mid = transceiver.Mid()
		}
		s.mediaMu.RLock()
		key.renditionID = s.publisherMIDs[mid]
		s.mediaMu.RUnlock()
		var exists bool
		rendition, exists = s.room.rendition(key.renditionID)
		if !exists || !codecMatchesRendition(remote.Codec().RTPCodecCapability, rendition) {
			s.manager.failSession(s, "publisher negotiated an unexpected stream rendition")
			return
		}
	}

	trackName := "screen-video"
	if remote.Kind() == webrtc.RTPCodecTypeAudio {
		trackName = "screen-audio"
	}
	local := newRelayTrack(
		remote.Codec().RTPCodecCapability,
		trackName+"-"+s.connectionID,
		"stream-"+strconv.FormatInt(s.channelID, 10),
		rendition,
	)
	if remote.Kind() == webrtc.RTPCodecTypeVideo {
		local.onDrop = func() {
			s.requestKeyFrame(key.renditionID)
		}
	}

	if !s.room.addTrack(roomTrack{
		key: key, track: local, codec: remote.Codec().RTPCodecCapability,
		rendition: rendition,
	}) {
		local.Close()
		s.manager.failSession(
			s,
			"duplicate stream media track",
		)
		return
	}
	if remote.Kind() == webrtc.RTPCodecTypeVideo {
		s.mediaMu.Lock()
		s.videoSSRC[key.renditionID] = uint32(remote.SSRC())
		s.mediaMu.Unlock()
		// Ask for the first key frame once. Further key frames are requested
		// when a viewer connects or explicitly reports picture loss.
		s.requestKeyFrame(key.renditionID)
	}
	safego.Go("stream/synchronizeViewers", func() {
		s.room.synchronizeViewers()
	})
	defer func() {
		local.Close()
		if remote.Kind() == webrtc.RTPCodecTypeVideo {
			s.mediaMu.Lock()
			delete(s.videoSSRC, key.renditionID)
			s.mediaMu.Unlock()
		}
		if s.room.removeTrack(key, local) {
			if remote.Kind() == webrtc.RTPCodecTypeVideo {
				s.room.disconnectViewersForRendition(
					key.renditionID,
					"selected stream rendition ended",
				)
			} else {
				safego.Go("stream/synchronizeViewers", func() {
					s.room.synchronizeViewers()
				})
			}
		}
	}()

	limiter := s.videoBitrate
	limitReason := "stream video bitrate limit exceeded"
	if remote.Kind() == webrtc.RTPCodecTypeAudio {
		limiter = s.audioBitrate
		limitReason = "stream audio bitrate limit exceeded"
	}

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
		if !limiter.allow(len(packet.Payload)) {
			s.scheduleFail(limitReason)
			return
		}

		// A write error belongs to one viewer binding (closed DTLS, transient
		// ENOBUFS); the packet still reached every other viewer. Leaving the
		// loop would end this rendition for the whole room, so only a failed
		// read from the publisher stops forwarding.
		_ = telemetry.Forward(telemetry.StreamRTP, func() error { return local.WriteRTP(&packet) })
	}
}

func (s *session) createOffer() error {
	s.negotiationMu.Lock()
	if s.closed.Load() {
		s.negotiationMu.Unlock()
		return ErrSessionNotFound
	}
	sdp, err := s.createOfferLocked(false)
	if err == nil && s.role == sessionPublisher {
		err = s.bindPublisherMIDs()
	}
	s.negotiationMu.Unlock()
	if err != nil {
		return err
	}
	s.sendOffer(sdp)
	return nil
}

func (s *session) bindPublisherMIDs() error {
	mids := make(map[string]string, len(s.publisherTransceivers))
	for transceiver, renditionID := range s.publisherTransceivers {
		mid := transceiver.Mid()
		if mid == "" {
			return errors.New("publisher video transceiver MID is missing")
		}
		if _, duplicate := mids[mid]; duplicate {
			return errors.New("publisher video transceiver MID is duplicated")
		}
		mids[mid] = renditionID
	}
	s.mediaMu.Lock()
	s.publisherMIDs = mids
	s.mediaMu.Unlock()
	return nil
}

func (s *session) synchronizeViewerTracks(force bool) error {
	if s.role != sessionViewer {
		return nil
	}
	s.negotiationMu.Lock()
	if s.closed.Load() {
		s.negotiationMu.Unlock()
		return ErrSessionNotFound
	}
	tracks := s.room.trackSnapshot(s.selectedRenditionID)
	// A PeerConnection without media sections produces an SDP answer without
	// ICE credentials in browsers. Wait for the publisher's first RTP track;
	// forwardTrack will call synchronizeViewers again as soon as it arrives.
	if len(tracks) == 0 && len(s.peer.GetTransceivers()) == 0 {
		s.negotiationMu.Unlock()
		return nil
	}

	desired := make(map[string]roomTrack, len(tracks))
	for _, value := range tracks {
		desired[value.track.ID()] = value
	}
	existing := make(map[string]struct{})
	changed := false

	for _, sender := range s.peer.GetSenders() {
		track := sender.Track()
		if track == nil {
			continue
		}
		if _, exists := desired[track.ID()]; !exists {
			if err := s.peer.RemoveTrack(sender); err != nil {
				s.negotiationMu.Unlock()
				return fmt.Errorf(
					"remove outgoing stream track: %w",
					err,
				)
			}
			changed = true
			continue
		}
		existing[track.ID()] = struct{}{}
	}

	for id, value := range desired {
		if _, exists := existing[id]; exists {
			continue
		}
		sender, err := s.peer.AddTrack(value.track)
		if err != nil {
			s.negotiationMu.Unlock()
			return fmt.Errorf(
				"add outgoing stream track: %w",
				err,
			)
		}
		changed = true
		if value.key.kind == webrtc.RTPCodecTypeVideo {
			transceiver := transceiverForSender(s.peer, sender)
			if transceiver == nil {
				s.negotiationMu.Unlock()
				return errors.New("outgoing stream video transceiver is missing")
			}
			if err := transceiver.SetCodecPreferences(
				s.manager.viewerCodecPreferences(value.codec),
			); err != nil {
				s.negotiationMu.Unlock()
				return fmt.Errorf(
					"prefer outgoing %s:%s stream codec: %w",
					value.rendition.Codec, value.rendition.Profile, err,
				)
			}
			safego.Go("stream/drainViewerRTCP", func() {
				drainViewerRTCP(sender, s.room, value.key.renditionID)
			})
		} else {
			safego.Go("stream/drainAudioRTCP", func() {
				drainAudioRTCP(sender)
			})
		}
	}

	if !changed && !force && !s.negotiationPending && !s.iceRestartPending {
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

func transceiverForSender(peer *webrtc.PeerConnection, sender *webrtc.RTPSender) *webrtc.RTPTransceiver {
	for _, transceiver := range peer.GetTransceivers() {
		if transceiver.Sender() == sender {
			return transceiver
		}
	}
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
		return "", fmt.Errorf("create stream WebRTC offer: %w", err)
	}

	s.negotiationPending = false
	s.iceRestartPending = false
	s.offerStarted = time.Now()
	s.handshake.Offer()
	return offer.SDP, nil
}

func (s *session) sendOffer(sdp string) {
	if s.role == sessionPublisher {
		// Renditions share one ingest ceiling, so each video m-section gets
		// its share. The browser encoder never targets more than that, which
		// keeps honest publishers clear of the ingest guard.
		renditions := max(1, len(s.publisherTransceivers))
		sdp = withVideoBandwidth(sdp, s.manager.maxVideoBitrateKbps/renditions)
	}
	if !s.manager.sink.SendOffer(s.connectionID, sdp) {
		s.scheduleFail("stream signaling connection was lost")
	}
}

func (s *session) acceptAnswer(sdp string) error {
	if sdp == "" {
		return errors.New("stream WebRTC answer SDP is required")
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
			telemetry.Observe(telemetry.StreamAnswer, time.Since(s.offerStarted), false)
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
	if (pending || restartPending) && s.role == sessionViewer {
		return s.synchronizeViewerTracks(false)
	}
	if restartPending {
		return s.restartICE()
	}
	return nil
}

func (s *session) addICECandidate(candidate ICECandidate) error {
	if candidate.Candidate == "" {
		return errors.New("stream ICE candidate is required")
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
	return s.peer.AddICECandidate(
		webrtc.ICECandidateInit{
			Candidate:        candidate.Candidate,
			SDPMid:           candidate.SDPMid,
			SDPMLineIndex:    candidate.SDPMLineIndex,
			UsernameFragment: candidate.UsernameFragment,
		},
	)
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

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.handshake.Stop()
		s.recoveryActive.Store(false)
		s.recovery.Stop()
		s.keyframeMu.Lock()
		for _, gate := range s.keyframeGates {
			if gate.timer != nil {
				gate.timer.Stop()
				gate.timer = nil
			}
			gate.pending = false
		}
		s.keyframeMu.Unlock()
		_ = s.peer.Close()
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
		if s.recoveryActive.Swap(false) {
			total := streamRecoverySucceededTotal.Add(1)
			log.Printf(
				"event=stream_media_recovery_succeeded total=%d connection_id=%s role=%s server_id=%d channel_id=%d",
				total, s.connectionID, s.roleName(), s.serverID, s.channelID,
			)
		}
		if s.role == sessionViewer {
			s.room.requestKeyFrame(s.selectedRenditionID)
		}

	case webrtc.PeerConnectionStateDisconnected:
		s.startRecovery(false)

	case webrtc.PeerConnectionStateFailed:
		s.startRecovery(true)

	case webrtc.PeerConnectionStateClosed:
		if !s.closed.Load() {
			s.scheduleFail("stream WebRTC connection closed")
		}

	default:
	}
}

func (s *session) startRecovery(immediate bool) {
	if s.closed.Load() {
		return
	}
	if s.recoveryActive.CompareAndSwap(false, true) {
		total := streamRecoveryStartedTotal.Add(1)
		log.Printf(
			"event=stream_media_recovery_started total=%d connection_id=%s role=%s server_id=%d channel_id=%d immediate=%t",
			total, s.connectionID, s.roleName(), s.serverID, s.channelID, immediate,
		)
	}
	s.recovery.Start(
		immediate,
		s.restartICE,
		func() {
			if s.closed.Load() ||
				s.peer.ConnectionState() == webrtc.PeerConnectionStateConnected {

				return
			}
			s.recoveryActive.Store(false)
			total := streamRecoveryExhaustedTotal.Add(1)
			log.Printf(
				"event=stream_media_recovery_exhausted total=%d connection_id=%s role=%s server_id=%d channel_id=%d",
				total, s.connectionID, s.roleName(), s.serverID, s.channelID,
			)
			s.manager.failSession(
				s,
				"stream WebRTC recovery exhausted",
			)
		},
	)
}

func (s *session) roleName() string {
	if s.role == sessionPublisher {
		return "publisher"
	}
	return "viewer"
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

func (s *session) requestKeyFrame(renditionID string) {
	if s.closed.Load() || s.videoSSRCFor(renditionID) == 0 {
		return
	}
	s.keyframeMu.Lock()
	if s.keyframeGates == nil {
		s.keyframeGates = make(map[string]*keyframeGate)
	}
	gate := s.keyframeGates[renditionID]
	if gate == nil {
		gate = &keyframeGate{}
		s.keyframeGates[renditionID] = gate
	}
	if wait := s.keyframeInterval - time.Since(gate.last); wait > 0 {
		if !gate.pending {
			gate.pending = true
			gate.timer = time.AfterFunc(wait, func() {
				safego.Run("stream/flushKeyFrame", func() {
					s.flushKeyFrame(renditionID)
				})
			})
		}
		s.keyframeMu.Unlock()
		return
	}
	gate.last = time.Now()
	s.keyframeMu.Unlock()
	s.writeKeyFrameRequest(renditionID)
}

// flushKeyFrame sends the trailing PLI of a coalesced burst so a viewer that
// joined inside the interval still receives a key frame promptly.
func (s *session) flushKeyFrame(renditionID string) {
	s.keyframeMu.Lock()
	gate := s.keyframeGates[renditionID]
	if gate == nil || !gate.pending {
		s.keyframeMu.Unlock()
		return
	}
	gate.pending = false
	gate.last = time.Now()
	s.keyframeMu.Unlock()
	s.writeKeyFrameRequest(renditionID)
}

func (s *session) videoSSRCFor(renditionID string) uint32 {
	s.mediaMu.RLock()
	defer s.mediaMu.RUnlock()
	return s.videoSSRC[renditionID]
}

func (s *session) writeKeyFrameRequest(renditionID string) {
	ssrc := s.videoSSRCFor(renditionID)
	if s.closed.Load() || ssrc == 0 || s.writeRTCP == nil {
		return
	}
	_ = s.writeRTCP([]rtcp.Packet{
		&rtcp.PictureLossIndication{MediaSSRC: ssrc},
	})
}

// requestRecovery handles a viewer-initiated recovery request with per-action
// cooldowns. Rate limited requests return nil: the viewer should treat them
// as acknowledged but ignored.
func (s *session) requestRecovery(action string) error {
	now := time.Now()
	s.recoveryMu.Lock()
	switch action {
	case RecoveryActionKeyframe:
		if now.Sub(s.lastKeyframeRequest) < s.keyframeCooldown {
			s.recoveryMu.Unlock()
			return nil
		}
		s.lastKeyframeRequest = now
		s.recoveryMu.Unlock()
		s.room.requestKeyFrame(s.selectedRenditionID)
		return nil

	case RecoveryActionICERestart:
		if now.Sub(s.lastICERestart) < s.iceCooldown {
			s.recoveryMu.Unlock()
			return nil
		}
		s.lastICERestart = now
		s.recoveryMu.Unlock()
		return s.restartICE()

	default:
		s.recoveryMu.Unlock()
		return ErrRecoveryActionInvalid
	}
}

func drainAudioRTCP(sender *webrtc.RTPSender) {
	buffer := make([]byte, 1500)
	for {
		if _, _, err := sender.Read(buffer); err != nil {
			return
		}
	}
}

func drainViewerRTCP(sender *webrtc.RTPSender, room *room, renditionID string) {
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, packet := range packets {
			switch packet.(type) {
			case *rtcp.PictureLossIndication,
				*rtcp.FullIntraRequest:

				room.requestKeyFrame(renditionID)
			}
		}
	}
}
