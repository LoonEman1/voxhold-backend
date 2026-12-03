package realtimehttp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/time/rate"

	"voxhold-backend/internal/account"
	"voxhold-backend/internal/channel"
	"voxhold-backend/internal/e2ee"
	"voxhold-backend/internal/httpapi"
	"voxhold-backend/internal/readstate"
	"voxhold-backend/internal/realtime"
	"voxhold-backend/internal/safego"
	serverDomain "voxhold-backend/internal/server"
	"voxhold-backend/internal/stream"
	"voxhold-backend/internal/telemetry"
	"voxhold-backend/internal/voice"
)

const (
	authenticationTimeout = 5 * time.Second
	writeTimeout          = 10 * time.Second
	pingTimeout           = 10 * time.Second
	pingInterval          = 30 * time.Second
	// Large-room Opus answers exceed 40 KiB before ICE candidates and JSON escaping.
	maxIncomingEventSize = 128 * 1024
)

type sessionTokenRef struct {
	mu    sync.RWMutex
	token string
}

func (r *sessionTokenRef) get() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.token
}

func (r *sessionTokenRef) set(token string) {
	r.mu.Lock()
	r.token = token
	r.mu.Unlock()
}

type Authenticator interface {
	Authenticate(
		ctx context.Context,
		token string,
	) (int64, error)
}

type ChannelAccess interface {
	CheckAccess(
		ctx context.Context,
		serverID int64,
		channelID int64,
		userID int64,
	) error

	CheckVoiceAccess(
		ctx context.Context,
		serverID int64,
		channelID int64,
		userID int64,
	) error
}

type MembershipLister interface {
	ListByUserID(
		ctx context.Context,
		userID int64,
	) ([]serverDomain.JoinedServer, error)
}

type ReadStateLister interface {
	ListByUserID(
		ctx context.Context,
		userID int64,
	) ([]readstate.ChannelRead, error)

	ListByChannelID(
		ctx context.Context,
		serverID int64,
		channelID int64,
		requesterUserID int64,
	) ([]readstate.ChannelRead, error)
}

type VoiceMedia interface {
	realtime.VoiceSessionCloser

	RoomFull(channelID int64) bool

	Join(
		connectionID string,
		userID int64,
		serverID int64,
		channelID int64,
		selfMute bool,
		selfDeaf bool,
	) error

	SetState(
		connectionID string,
		selfMute bool,
		selfDeaf bool,
	) error

	AcceptAnswer(connectionID string, sdp string) error

	AddICECandidate(
		connectionID string,
		candidate voice.ICECandidate,
	) error
}

type StreamMedia interface {
	Start(
		connectionID string,
		userID int64,
		serverID int64,
		channelID int64,
		codec stream.Codec,
		hasAudio bool,
	) error

	Watch(
		connectionID string,
		userID int64,
		serverID int64,
		channelID int64,
	) error

	AcceptAnswer(connectionID string, sdp string) error

	AddICECandidate(
		connectionID string,
		candidate stream.ICECandidate,
	) error

	RequestRecovery(connectionID string, action string) error
}

type RealtimeProtector interface {
	AcquireWebSocketIP(r *http.Request) (func(), bool)
	AcquireWebSocketUser(userID int64) (func(), bool)
	NewWebSocketEventLimiter() func() bool
}

type Handler struct {
	authenticator   Authenticator
	channelAccess   ChannelAccess
	memberships     MembershipLister
	readStates      ReadStateLister
	voiceMedia      VoiceMedia
	streamMedia     StreamMedia
	hub             *realtime.Hub
	voiceJoins      userLockSet
	protector       RealtimeProtector
	originPatterns  func() []string
	typing          typingLimiter
	encryption      VoiceEncryption
	voiceModeration VoiceModerationStore
}

// VoiceEncryption reports the end-to-end encryption policy of voice channels
// and which device keys are registered (FEAT-13).
type VoiceEncryption interface {
	ChannelRequired(ctx context.Context, channelID int64) (bool, error)
	DeviceActive(ctx context.Context, userID int64, deviceID string) (bool, error)
}

// SetVoiceEncryption enables encrypted voice channels.
func (h *Handler) SetVoiceEncryption(encryption VoiceEncryption) {
	h.encryption = encryption
}

// SetOriginPatterns installs a runtime source for authorized cross-origin
// WebSocket clients. Same-origin requests remain authorized by websocket.Accept.
func (h *Handler) SetOriginPatterns(source func() []string) {
	h.originPatterns = source
}

func NewHandler(
	authenticator Authenticator,
	channelAccess ChannelAccess,
	memberships MembershipLister,
	readStates ReadStateLister,
	voiceMedia VoiceMedia,
	streamMedia StreamMedia,
	hub *realtime.Hub,
	protectors ...RealtimeProtector,
) *Handler {
	handler := &Handler{
		authenticator: authenticator,
		channelAccess: channelAccess,
		memberships:   memberships,
		readStates:    readStates,
		voiceMedia:    voiceMedia,
		streamMedia:   streamMedia,
		hub:           hub,
	}
	if len(protectors) > 0 {
		handler.protector = protectors[0]
	}

	return handler
}
func (h *Handler) RegisterRoutes(
	mux *http.ServeMux,
) {
	mux.HandleFunc(
		"GET /api/v1/ws",
		h.connect,
	)
}

func (h *Handler) connect(
	w http.ResponseWriter,
	r *http.Request,
) {
	if h.protector != nil {
		releaseIP, ok := h.protector.AcquireWebSocketIP(r)
		if !ok {
			w.Header().Set("Retry-After", "30")
			httpapi.WriteError(
				w,
				http.StatusTooManyRequests,
				"too many WebSocket connections",
			)
			return
		}
		defer releaseIP()
	}

	originPatterns := []string{
		"http://wails.localhost",
		"https://wails.localhost",
	}
	if h.originPatterns != nil {
		originPatterns = h.originPatterns()
	}

	connection, err := websocket.Accept(
		w,
		r,
		&websocket.AcceptOptions{
			// Exact patterns come from the runtime CORS allow-list and include
			// the packaged Wails origins. Authentication still happens in the
			// first WebSocket event.
			OriginPatterns: originPatterns,
		},
	)
	if err != nil {
		log.Printf(
			"accept websocket connection: %v",
			err,
		)
		return
	}
	defer connection.CloseNow()

	connection.SetReadLimit(maxIncomingEventSize)

	authContext, cancel := context.WithTimeout(
		context.Background(),
		authenticationTimeout,
	)
	defer cancel()

	var event realtime.IncomingEvent

	if err := wsjson.Read(
		authContext,
		connection,
		&event,
	); err != nil {
		_ = connection.Close(
			websocket.StatusPolicyViolation,
			"authentication required",
		)
		return
	}

	if event.Type != realtime.EventAuthenticate {
		h.writeError(
			connection,
			event.RequestID,
			realtime.ErrorUnauthorized,
			"authentication must be the first event",
		)

		_ = connection.Close(
			websocket.StatusPolicyViolation,
			"authentication required",
		)
		return
	}

	var authentication realtime.AuthenticateData

	if err := json.Unmarshal(
		event.Data,
		&authentication,
	); err != nil {
		h.writeError(
			connection,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid authentication payload",
		)

		_ = connection.Close(
			websocket.StatusPolicyViolation,
			"invalid authentication payload",
		)
		return
	}

	authentication.Token = strings.TrimSpace(
		authentication.Token,
	)

	if authentication.Token == "" {
		h.writeError(
			connection,
			event.RequestID,
			realtime.ErrorUnauthorized,
			"session token is required",
		)

		_ = connection.Close(
			websocket.StatusPolicyViolation,
			"session token is required",
		)
		return
	}

	userID, err := h.authenticator.Authenticate(
		authContext,
		authentication.Token,
	)
	if err != nil {
		if errors.Is(err, account.ErrUnauthorized) {
			h.writeError(
				connection,
				event.RequestID,
				realtime.ErrorUnauthorized,
				"invalid or expired session",
			)

			_ = connection.Close(
				websocket.StatusPolicyViolation,
				"invalid or expired session",
			)
			return
		}

		log.Printf(
			"authenticate websocket connection: %v",
			err,
		)

		h.writeError(
			connection,
			event.RequestID,
			realtime.ErrorInternal,
			"internal server error",
		)

		_ = connection.Close(
			websocket.StatusInternalError,
			"internal server error",
		)
		return
	}

	if h.protector != nil {
		releaseUser, ok := h.protector.AcquireWebSocketUser(userID)
		if !ok {
			h.writeError(
				connection,
				event.RequestID,
				realtime.ErrorInvalidState,
				"too many active connections for this account",
			)
			_ = connection.Close(
				websocket.StatusTryAgainLater,
				"too many active connections",
			)
			return
		}
		defer releaseUser()
	}

	joinedServers, err := h.memberships.ListByUserID(
		authContext,
		userID,
	)
	if err != nil {
		log.Printf(
			"list websocket user memberships: %v",
			err,
		)
		_ = connection.Close(
			websocket.StatusInternalError,
			"internal server error",
		)
		return
	}

	serverIDs := make([]int64, 0, len(joinedServers))
	for _, joinedServer := range joinedServers {
		serverIDs = append(serverIDs, joinedServer.ID)
	}

	userReads, err := h.readStates.ListByUserID(
		authContext,
		userID,
	)
	if err != nil {
		log.Printf(
			"list websocket user read states: %v",
			err,
		)
		_ = connection.Close(
			websocket.StatusInternalError,
			"internal server error",
		)
		return
	}

	client := realtime.NewClient(
		userID,
		authentication.Token,
		serverIDs,
	)

	if authentication.MessageSync {
		client.EnableMessageSync()
	}
	if authentication.MultipleStreams {
		client.EnableMultipleStreams()
	}
	if !h.hub.Register(client) {
		_ = connection.Close(
			websocket.StatusInternalError,
			"failed to register connection",
		)
		return
	}

	defer h.hub.Unregister(client)

	confirmedUserID, err := h.authenticator.Authenticate(
		authContext,
		authentication.Token,
	)
	if err != nil || confirmedUserID != userID {
		status := websocket.StatusInternalError
		reason := "internal server error"

		if errors.Is(err, account.ErrUnauthorized) ||
			confirmedUserID != userID {

			status = websocket.StatusPolicyViolation
			reason = "invalid or expired session"
		} else {
			log.Printf(
				"confirm websocket session: %v",
				err,
			)
		}

		_ = connection.Close(status, reason)
		return
	}

	if err := writeEvent(
		connection,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventReady,
			Data: realtime.ReadyData{
				UserID:          userID,
				ProtocolVersion: realtime.ProtocolVersion,
				E2EEBatch:       true,
				MultipleStreams: true,
			},
		},
	); err != nil {
		log.Printf(
			"write websocket ready event: %v",
			err,
		)
		return
	}

	if err := queueEvent(
		client,
		realtime.OutgoingEvent{
			Type: realtime.EventReadSnapshot,
			Data: realtime.NewReadSnapshotData(
				userReads,
			),
		},
	); err != nil {
		log.Printf(
			"queue websocket read snapshot: %v",
			err,
		)
		return
	}

	connectionContext, stopConnection :=
		context.WithCancel(context.Background())

	defer stopConnection()

	h.serveConnection(
		connectionContext,
		connection,
		client,
		authentication.Token,
	)
}

func (h *Handler) serveConnection(
	parentContext context.Context,
	connection *websocket.Conn,
	client *realtime.Client,
	sessionToken string,
) {
	ctx, cancel := context.WithCancel(parentContext)
	defer cancel()

	tokenRef := &sessionTokenRef{token: sessionToken}
	readErrors := make(chan error, 1)
	writeErrors := make(chan error, 1)

	// The loops run behind a panic boundary: a recovered panic is reported
	// back through the error channel so serveConnection performs its normal
	// cleanup instead of hanging forever.
	safego.GuardedGo("realtime/readLoop",
		func() {
			readErrors <- h.readLoopWithToken(
				ctx,
				connection,
				client,
				tokenRef,
			)
		},
		func() {
			readErrors <- errors.New(
				"websocket read loop panicked",
			)
		},
	)

	safego.GuardedGo("realtime/writeLoop",
		func() {
			pingTicker := time.NewTicker(pingInterval)
			defer pingTicker.Stop()
			writeErrors <- h.writeLoopWithTokenPings(
				ctx,
				connection,
				client,
				tokenRef,
				pingTicker.C,
			)
		},
		func() {
			writeErrors <- errors.New(
				"websocket write loop panicked",
			)
		},
	)

	var connectionError error

	select {
	case connectionError = <-readErrors:
	case connectionError = <-writeErrors:
		// The writer can see a closed socket before the reader returns the
		// peer's close frame. Give the reader a chance to report its status.
		if connectionError != nil && websocket.CloseStatus(connectionError) == -1 {
			select {
			case readError := <-readErrors:
				if websocket.CloseStatus(readError) != -1 {
					connectionError = readError
				}
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	cancel()

	if connectionError == nil {
		return
	}

	closeStatus := websocket.CloseStatus(
		connectionError,
	)
	if !errors.Is(connectionError, context.Canceled) && (closeStatus == -1 || closeStatus == websocket.StatusAbnormalClosure || closeStatus == 4000) {
		h.hub.Disconnect(client)
	}

	if errors.Is(connectionError, context.Canceled) ||
		closeStatus == websocket.StatusNormalClosure ||
		closeStatus == websocket.StatusGoingAway {

		return
	}

	log.Printf(
		"websocket connection for user %d: %v",
		client.UserID(),
		connectionError,
	)
}

func (h *Handler) readLoop(
	ctx context.Context,
	connection *websocket.Conn,
	client *realtime.Client,
) error {
	return h.readLoopWithToken(ctx, connection, client, nil)
}

func (h *Handler) readLoopWithToken(
	ctx context.Context,
	connection *websocket.Conn,
	client *realtime.Client,
	tokenRef *sessionTokenRef,
) error {
	allowEvent := func() bool { return true }
	if h.protector != nil {
		allowEvent = h.protector.NewWebSocketEventLimiter()
	}
	// A batch must not multiply the per-connection relay budget without bound.
	// This allows full-room key/ACK bursts while counting every recipient.
	relayBudget := rate.NewLimiter(120, 240)

	for {
		var event realtime.IncomingEvent

		if err := wsjson.Read(
			ctx,
			connection,
			&event,
		); err != nil {
			return err
		}

		if !allowEvent() {
			client.CloseWithReason("event rate limit exceeded")
			_ = connection.Close(
				websocket.StatusPolicyViolation,
				"event rate limit exceeded",
			)
			return errors.New("WebSocket event rate limit exceeded")
		}
		relayCount := 0
		if event.Type == realtime.EventE2EEKey || event.Type == realtime.EventE2EEKeyRequest {
			relayCount = 1
		} else if event.Type == realtime.EventE2EEKeys {
			var batch realtime.E2EEKeyBatchData
			if json.Unmarshal(event.Data, &batch) == nil && len(batch.Keys) <= realtime.MaxE2EEBatchRecipients {
				relayCount = len(batch.Keys)
			}
		}
		if relayCount > 0 && !relayBudget.AllowN(time.Now(), relayCount) {
			client.CloseWithReason("e2ee relay rate limit exceeded")
			_ = connection.Close(websocket.StatusPolicyViolation, "e2ee relay rate limit exceeded")
			return errors.New("E2EE recipient rate limit exceeded")
		}

		if event.Type == realtime.EventAuthRefresh {
			if err := h.refreshSessionToken(ctx, client, event, tokenRef); err != nil {
				return err
			}
			continue
		}

		if err := h.handleIncomingEvent(
			ctx,
			client,
			event,
		); err != nil {
			return err
		}
	}
}

func (h *Handler) writeLoop(
	ctx context.Context,
	connection *websocket.Conn,
	client *realtime.Client,
	sessionToken string,
) error {
	pingTicker := time.NewTicker(pingInterval)
	defer pingTicker.Stop()
	return h.writeLoopWithPings(ctx, connection, client, sessionToken, pingTicker.C)
}

func (h *Handler) writeLoopWithPings(ctx context.Context, connection *websocket.Conn, client *realtime.Client, sessionToken string, pings <-chan time.Time) error {
	return h.writeLoopWithTokenPings(ctx, connection, client, &sessionTokenRef{token: sessionToken}, pings)
}

func (h *Handler) writeLoopWithTokenPings(ctx context.Context, connection *websocket.Conn, client *realtime.Client, tokenRef *sessionTokenRef, pings <-chan time.Time) error {
	authFailures := 0
	defer func() {
		stats := client.QueueStats()
		if stats.Resyncs > 0 || stats.Coalesced > 0 {
			log.Printf("event=websocket_queue_summary connection_id=%s user_id=%d high_watermark=%d coalesced=%d resyncs=%d", client.ConnectionID(), client.UserID(), stats.HighWatermark, stats.Coalesced, stats.Resyncs)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-client.Done():
			if reason := client.CloseReason(); reason != "" {
				_ = connection.Close(closeStatusFor(reason), reason)
			}

			return nil

		case <-client.OutgoingReady():
			event, ok := client.PopOutgoing()
			if !ok {
				continue
			}
			writeContext, cancel :=
				context.WithTimeout(
					ctx,
					writeTimeout,
				)

			telemetry.Observe(telemetry.WSQueue, event.QueueAge(), false)
			writeStarted := time.Now()
			data, shared, err := event.SharedJSON()
			if err == nil {
				if shared {
					err = connection.Write(writeContext, websocket.MessageText, data)
				} else {
					err = wsjson.Write(writeContext, connection, event)
				}
			}

			cancel()
			telemetry.Observe(telemetry.WSWrite, time.Since(writeStarted), err != nil)

			if err != nil {
				return err
			}

		case <-pings:
			authContext, cancel := context.WithTimeout(ctx, writeTimeout)
			authenticatedUserID, err := h.authenticator.Authenticate(authContext, tokenRef.get())
			cancel()
			if errors.Is(err, account.ErrUnauthorized) || (err == nil && authenticatedUserID != client.UserID()) {
				client.CloseWithReason("session expired or revoked")
				_ = connection.Close(websocket.StatusPolicyViolation, "session expired or revoked")
				return nil
			}
			if err != nil {
				authFailures++
				if authFailures == 1 {
					log.Printf("websocket session recheck temporarily unavailable: %v", err)
				}
				if authFailures >= 3 {
					_ = connection.Close(websocket.StatusTryAgainLater, "session check temporarily unavailable")
					return nil
				}
			} else {
				authFailures = 0
			}
			// An authentication timeout must not consume the transport ping budget.
			pingContext, cancel := context.WithTimeout(ctx, pingTimeout)
			err = connection.Ping(pingContext)
			cancel()
			if err != nil {
				return err
			}
		}
	}
}

func (h *Handler) refreshSessionToken(
	ctx context.Context,
	client *realtime.Client,
	event realtime.IncomingEvent,
	tokenRef *sessionTokenRef,
) error {
	var data realtime.AuthenticateData
	if err := json.Unmarshal(event.Data, &data); err != nil || strings.TrimSpace(data.Token) == "" {
		return queueError(client, event.RequestID, realtime.ErrorInvalidPayload, "session token is required")
	}
	if h.authenticator == nil {
		return queueError(client, event.RequestID, realtime.ErrorInternal, "authentication unavailable")
	}
	authContext, cancel := context.WithTimeout(ctx, authenticationTimeout)
	userID, err := h.authenticator.Authenticate(authContext, data.Token)
	cancel()
	if errors.Is(err, account.ErrUnauthorized) || (err == nil && userID != client.UserID()) {
		return queueError(client, event.RequestID, realtime.ErrorUnauthorized, "invalid or expired session")
	}
	if err != nil {
		return queueError(client, event.RequestID, realtime.ErrorInternal, "authentication check failed")
	}
	if tokenRef != nil {
		tokenRef.set(data.Token)
	}
	if h.hub != nil {
		h.hub.UpdateClientSessionToken(client, data.Token)
	}
	return queueEvent(client, realtime.OutgoingEvent{RequestID: event.RequestID, Type: realtime.EventAuthRefreshed})
}

func (h *Handler) handleIncomingEvent(
	ctx context.Context,
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	switch event.Type {
	case realtime.EventPing:
		return queueEvent(client, realtime.OutgoingEvent{RequestID: event.RequestID, Type: realtime.EventPong})
	case realtime.EventChannelSubscribe:
		return h.subscribeToChannel(
			ctx,
			client,
			event,
		)

	case realtime.EventChannelUnsubscribe:
		return h.unsubscribeFromChannel(
			client,
			event,
		)

	case realtime.EventTypingStart:
		return h.typingStart(client, event)

	case realtime.EventE2EEKey, realtime.EventE2EEKeyRequest:
		return h.relayE2EE(client, event)
	case realtime.EventE2EEKeys:
		return h.relayE2EEBatch(client, event)

	case realtime.EventVoiceJoin:
		return h.joinVoice(
			ctx,
			client,
			event,
		)

	case realtime.EventVoiceStateUpdate:
		return h.updateVoiceState(
			client,
			event,
		)

	case realtime.EventVoiceLeave:
		return h.leaveVoice(client, event)

	case realtime.EventVoiceModerate:
		return h.moderateVoice(ctx, client, event)

	case realtime.EventVoiceWebRTCAnswer:
		return h.acceptVoiceWebRTCAnswer(
			client,
			event,
		)

	case realtime.EventVoiceICECandidate:
		return h.addVoiceICECandidate(
			client,
			event,
		)

	case realtime.EventStreamStart:
		return h.startStream(client, event)

	case realtime.EventStreamWatch:
		return h.watchStream(client, event)

	case realtime.EventStreamStop,
		realtime.EventStreamLeave:

		return h.leaveStream(client, event)

	case realtime.EventStreamWebRTCAnswer:
		return h.acceptStreamWebRTCAnswer(client, event)

	case realtime.EventStreamICECandidate:
		return h.addStreamICECandidate(client, event)

	case realtime.EventStreamP2POffer,
		realtime.EventStreamP2PAnswer:

		return h.relayStreamP2PSession(client, event)

	case realtime.EventStreamP2PICECandidate:
		return h.relayStreamP2PICECandidate(client, event)

	case realtime.EventStreamP2PRestart:
		return h.requestStreamP2PRestart(client, event)

	case realtime.EventStreamRecoveryRequest:
		return h.requestStreamRecovery(client, event)

	default:
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidEvent,
			"unsupported event type",
		)
	}
}

func (h *Handler) joinVoice(
	ctx context.Context,
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	defer h.hub.LockChannelOperation()()
	var data realtime.VoiceJoinData

	if err := json.Unmarshal(event.Data, &data); err != nil {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid voice join payload",
		)
	}

	if data.ServerID <= 0 || data.ChannelID <= 0 {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"server_id and channel_id must be positive",
		)
	}

	allowed, err := h.checkVoiceChannelAccess(
		ctx,
		client,
		event.RequestID,
		data.ServerID,
		data.ChannelID,
	)
	if err != nil || !allowed {
		return err
	}

	required, ok, err := h.checkVoiceEncryption(ctx, client, event.RequestID, data)
	if err != nil || !ok {
		return err
	}

	unlockVoiceJoin := h.voiceJoins.lock(client.UserID())
	defer unlockVoiceJoin()

	allowed, err = h.checkVoiceChannelAccess(
		ctx,
		client,
		event.RequestID,
		data.ServerID,
		data.ChannelID,
	)
	if err != nil || !allowed {
		return err
	}

	var serverMute bool
	if h.voiceModeration != nil {
		serverMute, err = h.voiceModeration.Muted(ctx, data.ServerID, client.UserID())
		if err != nil {
			return voiceModerationError(client, event.RequestID, err)
		}
	}

	joined, ok := h.hub.JoinVoiceWithOptions(client, data, serverMute)
	joined.E2EERequired = required
	if !ok {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorForbidden,
			"not allowed to join voice channel",
		)
	}

	if err := queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventVoiceJoined,
			Data:      joined,
		},
	); err != nil {
		return err
	}

	if err := h.voiceMedia.Join(
		client.ConnectionID(),
		client.UserID(),
		data.ServerID,
		data.ChannelID,
		data.SelfMute || serverMute,
		data.SelfDeaf,
	); err != nil {
		h.hub.LeaveVoice(client)

		if errors.Is(err, voice.ErrRoomFull) {
			return queueError(
				client,
				event.RequestID,
				realtime.ErrorInvalidState,
				"voice channel is full",
			)
		}

		log.Printf("start WebRTC voice session: %v", err)

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInternal,
			"failed to start voice media session",
		)
	}

	// Signalling can close while the SFU is still creating the peer.
	select {
	case <-client.Done():
		h.voiceMedia.Leave(client.ConnectionID())
	default:
	}
	return nil
}

func (h *Handler) updateVoiceState(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	defer h.voiceJoins.lock(client.UserID())()
	var data realtime.VoiceStateUpdateData

	if err := json.Unmarshal(event.Data, &data); err != nil {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid voice state payload",
		)
	}

	current, active := h.hub.CurrentVoice(client)
	if !active {
		return queueError(client, event.RequestID, realtime.ErrorInvalidState, "voice channel is not joined")
	}
	if err := h.voiceMedia.SetState(
		client.ConnectionID(),
		data.SelfMute || current.ServerMute,
		data.SelfDeaf,
	); err != nil {
		if errors.Is(err, voice.ErrSessionNotFound) {
			h.hub.LeaveVoice(client)
			return queueError(
				client,
				event.RequestID,
				realtime.ErrorInvalidState,
				"WebRTC voice session is not active",
			)
		}

		log.Printf("update WebRTC voice state: %v", err)
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInternal,
			"failed to update voice media state",
		)
	}

	var selfVideo []bool
	if data.SelfVideo != nil {
		selfVideo = append(selfVideo, *data.SelfVideo)
	}
	participant, ok := h.hub.UpdateVoiceState(
		client,
		data.SelfMute,
		data.SelfDeaf,
		selfVideo...,
	)
	if !ok {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidState,
			"voice channel is not joined",
		)
	}

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventVoiceStateUpdated,
			Data:      participant,
		},
	)
}

func (h *Handler) acceptVoiceWebRTCAnswer(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.VoiceWebRTCAnswerData

	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.SDP) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid WebRTC answer payload",
		)
	}

	if err := h.voiceMedia.AcceptAnswer(
		client.ConnectionID(),
		data.SDP,
	); err != nil {
		return h.handleVoiceMediaInputError(
			client,
			event.RequestID,
			"accept WebRTC answer",
			err,
		)
	}

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventVoiceWebRTCAnswered,
			Data: realtime.VoiceWebRTCAnsweredData{
				Accepted: true,
			},
		},
	)
}

func (h *Handler) addVoiceICECandidate(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.VoiceICECandidateData

	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.Candidate) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid ICE candidate payload",
		)
	}

	err := h.voiceMedia.AddICECandidate(
		client.ConnectionID(),
		voice.ICECandidate{
			Candidate:        data.Candidate,
			SDPMid:           data.SDPMid,
			SDPMLineIndex:    data.SDPMLineIndex,
			UsernameFragment: data.UsernameFragment,
		},
	)
	if err != nil {
		return h.handleVoiceMediaInputError(
			client,
			event.RequestID,
			"add WebRTC ICE candidate",
			err,
		)
	}

	return nil
}

func (h *Handler) handleVoiceMediaInputError(
	client *realtime.Client,
	requestID string,
	operation string,
	err error,
) error {
	if errors.Is(err, voice.ErrSessionNotFound) {
		return queueError(
			client,
			requestID,
			realtime.ErrorInvalidState,
			"WebRTC voice session is not active",
		)
	}
	if errors.Is(err, voice.ErrTooManyICECandidates) {
		h.hub.LeaveVoice(client)
		return queueError(
			client,
			requestID,
			realtime.ErrorInvalidState,
			"too many pending ICE candidates",
		)
	}

	log.Printf("%s: %v", operation, err)
	return queueError(
		client,
		requestID,
		realtime.ErrorInvalidPayload,
		"invalid WebRTC signaling payload",
	)
}

func (h *Handler) leaveVoice(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	defer h.voiceJoins.lock(client.UserID())()
	left, ok := h.hub.LeaveVoice(client)
	if !ok {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidState,
			"voice channel is not joined",
		)
	}

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventVoiceLeft,
			Data:      left,
		},
	)
}

func (h *Handler) checkVoiceChannelAccess(
	ctx context.Context,
	client *realtime.Client,
	requestID string,
	serverID int64,
	channelID int64,
) (bool, error) {
	err := h.channelAccess.CheckVoiceAccess(
		ctx,
		serverID,
		channelID,
		client.UserID(),
	)
	if err == nil {
		return true, nil
	}

	switch {
	case errors.Is(err, channel.ErrVoiceRequired):
		return false, queueError(
			client,
			requestID,
			realtime.ErrorInvalidState,
			"channel is not a voice channel",
		)

	case errors.Is(err, channel.ErrNotFound),
		errors.Is(err, channel.ErrForbidden):

		return false, queueError(
			client,
			requestID,
			realtime.ErrorForbidden,
			"not allowed to join voice channel",
		)

	default:
		log.Printf("check voice channel access: %v", err)

		return false, queueError(
			client,
			requestID,
			realtime.ErrorInternal,
			"internal server error",
		)
	}
}

func (h *Handler) subscribeToChannel(
	ctx context.Context,
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.ChannelSubscriptionData

	if err := json.Unmarshal(
		event.Data,
		&data,
	); err != nil {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid channel subscription payload",
		)
	}

	if data.ServerID <= 0 || data.ChannelID <= 0 {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"server_id and channel_id must be positive",
		)
	}

	allowed, err := h.checkChannelAccess(
		ctx,
		client,
		event.RequestID,
		data,
	)
	if err != nil || !allowed {
		return err
	}

	h.hub.Subscribe(
		client,
		data.ServerID,
		data.ChannelID,
	)

	allowed, err = h.checkChannelAccess(
		ctx,
		client,
		event.RequestID,
		data,
	)
	if err != nil || !allowed {
		h.hub.Unsubscribe(
			client,
			data.ChannelID,
		)
		return err
	}

	channelReads, err := h.readStates.ListByChannelID(
		ctx,
		data.ServerID,
		data.ChannelID,
		client.UserID(),
	)
	sendReadSnapshot := true
	if err != nil {
		if errors.Is(err, readstate.ErrTextChannelRequired) {
			sendReadSnapshot = false
		} else {
			h.hub.Unsubscribe(client, data.ChannelID)

			if errors.Is(err, readstate.ErrForbidden) ||
				errors.Is(err, readstate.ErrChannelNotFound) {

				return queueError(
					client,
					event.RequestID,
					realtime.ErrorForbidden,
					"not allowed to subscribe to channel",
				)
			}

			log.Printf(
				"list channel read snapshot: %v",
				err,
			)
			return queueError(
				client,
				event.RequestID,
				realtime.ErrorInternal,
				"internal server error",
			)
		}
	}

	if err := queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventChannelSubscribed,
			Data:      data,
		},
	); err != nil {
		return err
	}

	if !sendReadSnapshot {
		return nil
	}

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			Type: realtime.EventChannelReadSnapshot,
			Data: realtime.NewChannelReadSnapshotData(
				data.ServerID,
				data.ChannelID,
				channelReads,
			),
		},
	)
}

func (h *Handler) checkChannelAccess(
	ctx context.Context,
	client *realtime.Client,
	requestID string,
	data realtime.ChannelSubscriptionData,
) (bool, error) {
	err := h.channelAccess.CheckAccess(
		ctx,
		data.ServerID,
		data.ChannelID,
		client.UserID(),
	)
	if err == nil {
		return true, nil
	}

	if errors.Is(err, channel.ErrNotFound) ||
		errors.Is(err, channel.ErrForbidden) {

		return false, queueError(
			client,
			requestID,
			realtime.ErrorForbidden,
			"not allowed to subscribe to channel",
		)
	}

	log.Printf(
		"check channel subscription access: %v",
		err,
	)

	return false, queueError(
		client,
		requestID,
		realtime.ErrorInternal,
		"internal server error",
	)
}

func (h *Handler) unsubscribeFromChannel(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.ChannelSubscriptionData

	if err := json.Unmarshal(
		event.Data,
		&data,
	); err != nil {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid channel unsubscription payload",
		)
	}

	if data.ServerID <= 0 || data.ChannelID <= 0 {
		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"server_id and channel_id must be positive",
		)
	}

	h.hub.Unsubscribe(
		client,
		data.ChannelID,
	)

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventChannelUnsubscribed,
			Data:      data,
		},
	)
}

// closeStatusFor maps a server-side close reason to its WebSocket status. A
// restart must not look like a policy violation: clients treat 1008 as a
// lost session and stop reconnecting.
func closeStatusFor(reason string) websocket.StatusCode {
	if reason == realtime.CloseReasonServerShutdown {
		return websocket.StatusServiceRestart
	}
	return websocket.StatusPolicyViolation
}

func queueError(
	client *realtime.Client,
	requestID string,
	code realtime.ErrorCode,
	message string,
) error {
	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: requestID,
			Type:      realtime.EventError,
			Data: realtime.ErrorData{
				Code:    code,
				Message: message,
			},
		},
	)
}

func queueEvent(
	client *realtime.Client,
	event realtime.OutgoingEvent,
) error {
	if client.Send(event) {
		return nil
	}

	return errors.New(
		"websocket client outgoing queue is full",
	)
}

func (h *Handler) writeError(
	connection *websocket.Conn,
	requestID string,
	code realtime.ErrorCode,
	message string,
) {
	if err := writeEvent(
		connection,
		realtime.OutgoingEvent{
			RequestID: requestID,
			Type:      realtime.EventError,
			Data: realtime.ErrorData{
				Code:    code,
				Message: message,
			},
		},
	); err != nil {
		log.Printf(
			"write websocket error event: %v",
			err,
		)
	}
}

func writeEvent(
	connection *websocket.Conn,
	event realtime.OutgoingEvent,
) error {
	ctx, cancel := context.WithTimeout(
		context.Background(),
		writeTimeout,
	)
	defer cancel()

	return wsjson.Write(
		ctx,
		connection,
		event,
	)
}

// checkVoiceEncryption makes the whole channel use one mode: an encrypted
// channel admits only clients with a registered device key, and a plain one
// rejects encrypting clients, whose audio nobody else could decode.
func (h *Handler) checkVoiceEncryption(ctx context.Context, client *realtime.Client, requestID string, data realtime.VoiceJoinData) (required bool, ok bool, err error) {
	if h.encryption == nil {
		if data.E2EEDeviceID != "" {
			return false, false, queueError(client, requestID, realtime.ErrorInvalidState, "voice channel does not use end-to-end encryption")
		}
		return false, true, nil
	}
	required, err = h.encryption.ChannelRequired(ctx, data.ChannelID)
	if err != nil {
		log.Printf("check voice channel encryption: %v", err)
		return false, false, queueError(client, requestID, realtime.ErrorInternal, "internal server error")
	}
	switch {
	case required && data.E2EEDeviceID == "":
		return true, false, queueError(client, requestID, realtime.ErrorInvalidState, "voice channel requires end-to-end encryption")
	case !required && data.E2EEDeviceID != "":
		return false, false, queueError(client, requestID, realtime.ErrorInvalidState, "voice channel does not use end-to-end encryption")
	case !required:
		return false, true, nil
	}
	active, err := h.encryption.DeviceActive(ctx, client.UserID(), data.E2EEDeviceID)
	if err != nil {
		log.Printf("check e2ee device: %v", err)
		return true, false, queueError(client, requestID, realtime.ErrorInternal, "internal server error")
	}
	if !active {
		return true, false, queueError(client, requestID, realtime.ErrorInvalidState, "e2ee device is not registered")
	}
	return true, true, nil
}

// relayE2EE forwards a wrapped sender key or a key request to one device in
// the sender's encrypted voice channel. Unroutable messages (the recipient
// left meanwhile) are dropped silently; the payload is never parsed or logged.
func (h *Handler) relayE2EE(client *realtime.Client, event realtime.IncomingEvent) error {
	var data realtime.E2EERelayData
	if err := json.Unmarshal(event.Data, &data); err != nil || data.ChannelID <= 0 || data.RecipientUserID <= 0 || !e2ee.ValidDeviceID(data.RecipientDeviceID) {
		return queueError(client, event.RequestID, realtime.ErrorInvalidPayload, "invalid e2ee relay payload")
	}
	if event.Type == realtime.EventE2EEKeyRequest {
		data.Payload = ""
	} else if data.Payload == "" || len(data.Payload) > e2ee.MaxRelayPayload || !base64Text(data.Payload) {
		return queueError(client, event.RequestID, realtime.ErrorInvalidPayload, "e2ee payload must be base64 up to 1 KiB")
	}
	data.SenderUserID, data.SenderDeviceID, data.SenderConnectionID = 0, "", ""
	h.hub.RelayVoiceE2EE(client, event.Type, data)
	return nil
}

func base64Text(value string) bool {
	for _, r := range value {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=') {
			return false
		}
	}
	return true
}
