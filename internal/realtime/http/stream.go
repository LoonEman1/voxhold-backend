package realtimehttp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"

	"voxhold-backend/internal/realtime"
	"voxhold-backend/internal/stream"
)

func (h *Handler) startStream(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	defer h.hub.LockChannelOperation()()
	var data realtime.StreamStartData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		data.ServerID <= 0 || data.ChannelID <= 0 ||
		(data.Mode != realtime.StreamModeServer &&
			data.Mode != realtime.StreamModeP2P) ||
		!validStreamCodec(data.Codec) {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid stream start payload",
		)
	}

	if checker, ok := h.channelAccess.(interface {
		CheckStreamAccess(context.Context, int64, int64, int64) error
	}); ok {
		if err := checker.CheckStreamAccess(context.Background(), data.ServerID, data.ChannelID, client.UserID()); err != nil {
			return queueError(client, event.RequestID, realtime.ErrorForbidden, "stream permission denied")
		}
	}
	streamData, err := h.hub.StartStreamWithRenditions(
		client,
		data.ServerID,
		data.ChannelID,
		data.Mode,
		data.Codec,
		data.HasAudio,
		data.Renditions,
	)
	if err != nil {
		return queueStreamStateError(client, event.RequestID, err)
	}

	if data.Mode == realtime.StreamModeServer {
		err = startStreamMedia(
			h.streamMedia, client.ConnectionID(), client.UserID(),
			data.ServerID, data.ChannelID, stream.Codec(data.Codec),
			data.HasAudio, mediaStreamRenditions(streamData.Renditions),
		)
		if err != nil {
			h.hub.LeaveStream(
				client,
				"failed to start stream media session",
			)
			log.Printf("start WebRTC stream publisher: %v", err)
			return queueError(
				client,
				event.RequestID,
				realtime.ErrorInternal,
				"failed to start stream media session",
			)
		}
		select {
		case <-client.Done():
			h.hub.LeaveStream(client, "signaling closed")
			if closer, ok := h.streamMedia.(interface{ Leave(string) }); ok {
				closer.Leave(client.ConnectionID())
			}
			return nil
		default:
		}
	}

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventStreamStarted,
			Data:      streamData,
		},
	)
}

func validStreamCodec(codec realtime.StreamCodec) bool {
	switch codec {
	case realtime.StreamCodecVP8, realtime.StreamCodecVP9,
		realtime.StreamCodecH264, realtime.StreamCodecAV1:
		return true
	default:
		return false
	}
}

func (h *Handler) watchStream(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	defer h.hub.LockChannelOperation()()
	var data realtime.StreamWatchData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		data.ServerID <= 0 || data.ChannelID <= 0 {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid stream watch payload",
		)
	}

	watching, err := h.hub.WatchStreamWithCapabilities(
		client,
		data.ServerID,
		data.ChannelID,
		data.SupportedDynamicRanges,
		data.CodecProfiles,
		data.PublisherConnectionID,
	)
	if err != nil {
		return queueStreamStateError(client, event.RequestID, err)
	}

	if watching.Stream.Mode == realtime.StreamModeServer {
		err = watchStreamMedia(
			h.streamMedia, client.ConnectionID(), client.UserID(),
			data.ServerID, data.ChannelID, watching.SelectedRenditionID, watching.Stream.PublisherConnectionID,
		)
		if err != nil {
			h.hub.LeaveStream(
				client,
				"failed to start stream viewer session",
			)
			if errors.Is(err, stream.ErrViewerLimit) {
				return queueError(
					client,
					event.RequestID,
					realtime.ErrorInvalidState,
					"stream viewer limit reached",
				)
			}
			log.Printf("start WebRTC stream viewer: %v", err)
			return queueError(
				client,
				event.RequestID,
				realtime.ErrorInternal,
				"failed to start stream viewer session",
			)
		}
		select {
		case <-client.Done():
			h.hub.LeaveStream(client, "signaling closed")
			if closer, ok := h.streamMedia.(interface{ Leave(string) }); ok {
				closer.Leave(client.ConnectionID())
			}
			return nil
		default:
		}
	}

	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventStreamWatching,
			Data:      watching,
		},
	)
}

func mediaStreamRenditions(values []realtime.StreamRenditionData) []stream.Rendition {
	result := make([]stream.Rendition, 0, len(values))
	for _, value := range values {
		result = append(result, stream.Rendition{
			ID:             value.ID,
			Codec:          stream.Codec(value.Codec),
			Profile:        value.Profile,
			DynamicRange:   string(value.DynamicRange),
			BitDepth:       value.BitDepth,
			ColorPrimaries: string(value.ColorPrimaries),
			Transfer:       string(value.Transfer),
			Matrix:         string(value.Matrix),
		})
	}
	return result
}

type renditionStreamMedia interface {
	StartWithRenditions(
		connectionID string,
		userID int64,
		serverID int64,
		channelID int64,
		codec stream.Codec,
		hasAudio bool,
		renditions []stream.Rendition,
	) error
	WatchRendition(
		connectionID string,
		userID int64,
		serverID int64,
		channelID int64,
		selectedRenditionID string,
	) error
}

func startStreamMedia(
	media StreamMedia,
	connectionID string,
	userID int64,
	serverID int64,
	channelID int64,
	codec stream.Codec,
	hasAudio bool,
	renditions []stream.Rendition,
) error {
	if enhanced, ok := media.(renditionStreamMedia); ok {
		return enhanced.StartWithRenditions(
			connectionID, userID, serverID, channelID, codec, hasAudio, renditions,
		)
	}
	if len(renditions) != 1 || renditions[0].DynamicRange != "sdr" {
		return errors.New("stream media does not support HDR renditions")
	}
	return media.Start(connectionID, userID, serverID, channelID, codec, hasAudio)
}

func watchStreamMedia(
	media StreamMedia,
	connectionID string,
	userID int64,
	serverID int64,
	channelID int64,
	selectedRenditionID string,
	publisherConnectionIDs ...string,
) error {
	if enhanced, ok := media.(interface {
		WatchRenditionForPublisher(string, int64, int64, int64, string, string) error
	}); ok && len(publisherConnectionIDs) == 1 {
		return enhanced.WatchRenditionForPublisher(connectionID, userID, serverID, channelID, publisherConnectionIDs[0], selectedRenditionID)
	}
	if enhanced, ok := media.(renditionStreamMedia); ok {
		return enhanced.WatchRendition(
			connectionID, userID, serverID, channelID, selectedRenditionID,
		)
	}
	if selectedRenditionID != "sdr" {
		return errors.New("stream media does not support the selected rendition")
	}
	return media.Watch(connectionID, userID, serverID, channelID)
}

func (h *Handler) leaveStream(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	data, publisher := h.hub.LeaveStream(
		client,
		"stream stopped by user",
	)
	if data.ChannelID == 0 {
		// Closing the old peer can race a viewer's leave/watch recovery.
		// The desired state is already reached; acknowledge the leave so the
		// client can recreate its viewer instead of abandoning recovery.
		return queueEvent(client, realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventStreamLeft,
			Data:      data,
		})
	}

	eventType := realtime.EventStreamLeft
	if publisher {
		eventType = realtime.EventStreamStopped
	}
	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      eventType,
			Data:      data,
		},
	)
}

func (h *Handler) acceptStreamWebRTCAnswer(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.StreamWebRTCAnswerData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.SDP) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid stream WebRTC answer payload",
		)
	}
	if err := h.streamMedia.AcceptAnswer(
		client.ConnectionID(),
		data.SDP,
	); err != nil {
		return h.handleStreamMediaInputError(
			client,
			event.RequestID,
			"accept stream WebRTC answer",
			err,
		)
	}
	return queueEvent(
		client,
		realtime.OutgoingEvent{
			RequestID: event.RequestID,
			Type:      realtime.EventStreamWebRTCAnswered,
			Data: realtime.StreamWebRTCAnsweredData{
				Accepted: true,
			},
		},
	)
}

func (h *Handler) addStreamICECandidate(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.StreamICECandidateData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.Candidate) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid stream ICE candidate payload",
		)
	}
	err := h.streamMedia.AddICECandidate(
		client.ConnectionID(),
		stream.ICECandidate{
			Candidate:        data.Candidate,
			SDPMid:           data.SDPMid,
			SDPMLineIndex:    data.SDPMLineIndex,
			UsernameFragment: data.UsernameFragment,
		},
	)
	if err != nil {
		return h.handleStreamMediaInputError(
			client,
			event.RequestID,
			"add stream WebRTC ICE candidate",
			err,
		)
	}
	return nil
}

func (h *Handler) handleStreamMediaInputError(
	client *realtime.Client,
	requestID string,
	operation string,
	err error,
) error {
	if errors.Is(err, stream.ErrSessionNotFound) {
		return queueError(
			client,
			requestID,
			realtime.ErrorInvalidState,
			"stream WebRTC session is not active",
		)
	}
	if errors.Is(err, stream.ErrTooManyICECandidates) {
		h.hub.LeaveStream(client, "too many pending ICE candidates")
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
		"invalid stream WebRTC signaling payload",
	)
}

func (h *Handler) relayStreamP2PSession(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.StreamP2PSessionData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.TargetConnectionID) == "" ||
		strings.TrimSpace(data.SDP) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid P2P stream session payload",
		)
	}
	if err := h.hub.RelayStreamP2PSession(
		client,
		data.TargetConnectionID,
		data.SDP,
		event.Type,
	); err != nil {
		return queueStreamStateError(client, event.RequestID, err)
	}
	return nil
}

func (h *Handler) relayStreamP2PICECandidate(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.StreamP2PICECandidateData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.TargetConnectionID) == "" ||
		strings.TrimSpace(data.Candidate) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid P2P stream ICE candidate payload",
		)
	}
	if err := h.hub.RelayStreamP2PICECandidate(
		client,
		data,
	); err != nil {
		return queueStreamStateError(client, event.RequestID, err)
	}
	return nil
}

func (h *Handler) requestStreamP2PRestart(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.StreamP2PRestartData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		strings.TrimSpace(data.TargetConnectionID) == "" {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid P2P stream restart payload",
		)
	}
	if err := h.hub.RequestStreamP2PRestart(
		client,
		data.TargetConnectionID,
	); err != nil {
		return queueStreamStateError(client, event.RequestID, err)
	}
	return nil
}

func (h *Handler) requestStreamRecovery(
	client *realtime.Client,
	event realtime.IncomingEvent,
) error {
	var data realtime.StreamRecoveryRequestData
	if err := json.Unmarshal(event.Data, &data); err != nil ||
		data.ServerID <= 0 || data.ChannelID <= 0 ||
		!realtime.ValidStreamRecoveryAction(data.Action) {

		return queueError(
			client,
			event.RequestID,
			realtime.ErrorInvalidPayload,
			"invalid stream recovery request payload",
		)
	}
	if err := h.hub.RequestStreamRecovery(
		client,
		data.ServerID,
		data.ChannelID,
		data.Action,
	); err != nil {
		return queueStreamStateError(client, event.RequestID, err)
	}
	if err := h.streamMedia.RequestRecovery(
		client.ConnectionID(),
		string(data.Action),
	); err != nil {
		return h.handleStreamMediaInputError(
			client,
			event.RequestID,
			"request stream recovery",
			err,
		)
	}
	return nil
}

func queueStreamStateError(
	client *realtime.Client,
	requestID string,
	err error,
) error {
	message := "stream is not available"
	code := realtime.ErrorInvalidState
	switch {
	case errors.Is(err, realtime.ErrStreamVoiceRequired):
		message = "join the same voice channel first"
	case errors.Is(err, realtime.ErrStreamPublisherLimit):
		return queueError(client, requestID, realtime.ErrorInvalidState, "channel stream publisher limit reached")
	case errors.Is(err, realtime.ErrStreamAlreadyActive):
		message = "stream is already active"
	case errors.Is(err, realtime.ErrStreamViewerLimit):
		message = "stream viewer limit reached"
	case errors.Is(err, realtime.ErrStreamP2PRelation):
		message = "P2P stream peer is not allowed"
		code = realtime.ErrorForbidden
	case errors.Is(err, realtime.ErrStreamRenditionsInvalid):
		message = "stream renditions are invalid"
		code = realtime.ErrorInvalidPayload
	case errors.Is(err, realtime.ErrStreamRenditionUnavailable):
		message = "compatible stream rendition is not available"
	}
	return queueError(client, requestID, code, message)
}
