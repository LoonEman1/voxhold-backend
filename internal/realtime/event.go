package realtime

import (
	"encoding/json"
	"time"
	"voxhold-backend/internal/message"
)

const ProtocolVersion = 6

type EventType string

const (
	EventAuthenticate  EventType = "auth"
	EventAuthRefresh   EventType = "auth.refresh"
	EventAuthRefreshed EventType = "auth.refreshed"
	EventReady         EventType = "ready"
	EventError         EventType = "error"
	EventPing          EventType = "ping"
	EventPong          EventType = "pong"

	EventChannelSubscribe    EventType = "channel.subscribe"
	EventChannelSubscribed   EventType = "channel.subscribed"
	EventChannelUnsubscribe  EventType = "channel.unsubscribe"
	EventChannelUnsubscribed EventType = "channel.unsubscribed"

	// Ephemeral typing indicator: nothing is stored.
	EventTypingStart EventType = "typing.start"
	EventTyping      EventType = "typing"

	EventServerMemberRemoved     EventType = "server.member_removed"
	EventServerMemberJoined      EventType = "server.member_joined"
	EventServerMemberRoleUpdated EventType = "server.member_role_updated"
	EventServerDeleted           EventType = "server.deleted"

	EventInvitationReceived EventType = "invitation.received"

	EventChannelCreated EventType = "channel.created"
	EventChannelUpdated EventType = "channel.updated"
	EventChannelDeleted EventType = "channel.deleted"

	EventReadSnapshot        EventType = "read.snapshot"
	EventChannelReadSnapshot EventType = "channel.read_snapshot"
	EventChannelRead         EventType = "channel.read"

	EventMessageCreated              EventType = "message.created"
	EventMessageUpdated              EventType = "message.updated"
	EventMessageDeleted              EventType = "message.deleted"
	EventNotificationMessage         EventType = "notification.message"
	EventNotificationSettingsUpdated EventType = "notification.settings_updated"
)

type IncomingEvent struct {
	RequestID string          `json:"request_id,omitempty"`
	Type      EventType       `json:"type"`
	Data      json.RawMessage `json:"data,omitempty"`
}

type OutgoingEvent struct {
	queuedAt  time.Time
	encoding  *eventEncoding
	RequestID string    `json:"request_id,omitempty"`
	Type      EventType `json:"type"`
	Data      any       `json:"data,omitempty"`
}

type AuthenticateData struct {
	Token           string `json:"token"`
	MessageSync     bool   `json:"message_sync,omitempty"`
	MultipleStreams bool   `json:"multi_streams,omitempty"`
}

type ReadyData struct {
	UserID          int64 `json:"user_id"`
	ProtocolVersion int   `json:"protocol_version"`
	E2EEBatch       bool  `json:"e2ee_batch,omitempty"`
	MultipleStreams bool  `json:"multi_streams,omitempty"`
}

type ChannelSubscriptionData struct {
	ServerID  int64 `json:"server_id"`
	ChannelID int64 `json:"channel_id"`
}

type ErrorCode string

const (
	ErrorInvalidEvent   ErrorCode = "invalid_event"
	ErrorInvalidPayload ErrorCode = "invalid_payload"
	ErrorUnauthorized   ErrorCode = "unauthorized"
	ErrorForbidden      ErrorCode = "forbidden"
	ErrorInvalidState   ErrorCode = "invalid_state"
	ErrorInternal       ErrorCode = "internal_error"
)

type ErrorData struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

type MessageAuthorData struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
}

type MessageCreatedData struct {
	Poll            *message.Poll             `json:"poll,omitempty"`
	Attachments     []message.Attachment      `json:"attachments,omitempty"`
	ThreadRootID    *int64                    `json:"thread_root_id,omitempty"`
	CommentCount    int64                     `json:"comment_count"`
	ClientMessageID string                    `json:"client_message_id,omitempty"`
	ID              int64                     `json:"id"`
	ChannelID       int64                     `json:"channel_id"`
	Author          MessageAuthorData         `json:"author"`
	Content         string                    `json:"content"`
	CreatedAt       int64                     `json:"created_at"`
	EditedAt        *int64                    `json:"edited_at"`
	Revision        int64                     `json:"revision"`
	Reply           *message.ReplyReference   `json:"reply,omitempty"`
	Forward         *message.ForwardReference `json:"forward,omitempty"`
}

type ServerMemberRemovedData struct {
	ServerID int64 `json:"server_id"`
	UserID   int64 `json:"user_id"`
}

type ServerMemberData struct {
	UserID        int64   `json:"user_id"`
	Username      string  `json:"username"`
	CreatedAt     int64   `json:"created_at"`
	Role          string  `json:"role"`
	JoinedAt      int64   `json:"joined_at"`
	About         string  `json:"about"`
	CountryCode   *string `json:"country_code"`
	LastSeenAt    *int64  `json:"last_seen_at"`
	AvatarVersion *string `json:"avatar_version"`
}

type ServerMemberChangedData struct {
	ServerID int64            `json:"server_id"`
	Member   ServerMemberData `json:"member"`
}

type InvitationReceivedData struct {
	ID              int64  `json:"id"`
	ServerID        int64  `json:"server_id"`
	ServerName      string `json:"server_name"`
	InviterUserID   int64  `json:"inviter_user_id"`
	InviterUsername string `json:"inviter_username"`
	InviteeUserID   int64  `json:"invitee_user_id"`
	Status          string `json:"status"`
	ExpiresAt       int64  `json:"expires_at"`
	CreatedAt       int64  `json:"created_at"`
}

type ChannelData struct {
	CommentsEnabled  bool   `json:"comments_enabled"`
	ID               int64  `json:"id"`
	ServerID         int64  `json:"server_id"`
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	Position         int64  `json:"position"`
	CreatedBy        int64  `json:"created_by"`
	AccessRestricted bool   `json:"access_restricted"`
	CreatedAt        int64  `json:"created_at"`
}

type ChannelDeletedData struct {
	ServerID  int64 `json:"server_id"`
	ChannelID int64 `json:"channel_id"`
}

type ChannelReadData struct {
	ServerID          int64 `json:"server_id"`
	ChannelID         int64 `json:"channel_id"`
	UserID            int64 `json:"user_id"`
	LastReadMessageID int64 `json:"last_read_message_id"`
	UpdatedAt         int64 `json:"updated_at"`
}

type ReadSnapshotData struct {
	Reads []ChannelReadData `json:"reads"`
}

type ChannelReadSnapshotData struct {
	ServerID  int64             `json:"server_id"`
	ChannelID int64             `json:"channel_id"`
	Reads     []ChannelReadData `json:"reads"`
}

type ServerDeletedData struct {
	ServerID int64 `json:"server_id"`
}

func (e OutgoingEvent) QueueAge() time.Duration {
	if e.queuedAt.IsZero() {
		return 0
	}
	return time.Since(e.queuedAt)
}

// TypingData is both the typing.start payload (server_id, channel_id) and the
// outgoing typing event (user_id, expires_at are set by the server).
type TypingData struct {
	ServerID  int64 `json:"server_id"`
	ChannelID int64 `json:"channel_id"`
	UserID    int64 `json:"user_id,omitempty"`
	ExpiresAt int64 `json:"expires_at,omitempty"`
}

// EventChannelID lets the outgoing filter apply channel access to typing.
func (d TypingData) EventChannelID() int64 { return d.ChannelID }
