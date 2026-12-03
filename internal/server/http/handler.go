package serverhttp

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"voxhold-backend/internal/account"
	"voxhold-backend/internal/httpapi"
	"voxhold-backend/internal/server"
)

type Service interface {
	GetInstance(ctx context.Context) (server.Instance, error)

	Create(
		ctx context.Context,
		createdBy int64,
		input server.CreateInput,
	) (server.Server, error)

	Update(
		ctx context.Context,
		serverID int64,
		userID int64,
		input server.UpdateInput,
	) (server.Server, error)

	Delete(
		ctx context.Context,
		serverID int64,
		userID int64,
	) error

	DeleteAccount(
		ctx context.Context,
		userID int64,
	) error

	ListByUserID(
		ctx context.Context,
		userID int64,
	) ([]server.JoinedServer, error)

	ListMembers(
		ctx context.Context,
		serverID int64,
		requesterUserID int64,
	) ([]server.ServerMember, error)

	UpdateMemberRole(
		ctx context.Context,
		serverID int64,
		requesterUserID int64,
		targetUserID int64,
		input server.UpdateMemberRoleInput,
	) (server.ServerMember, error)

	BanMember(
		ctx context.Context,
		serverID int64,
		requesterUserID int64,
		targetUserID int64,
	) error

	SetMemberTimeout(ctx context.Context, serverID, requesterUserID, targetUserID int64, until *int64) error

	BanMemberWithReason(ctx context.Context, serverID, requesterUserID, targetUserID int64, reason string) error
	ListBans(ctx context.Context, serverID, requesterUserID int64) ([]server.Ban, error)
	Unban(ctx context.Context, serverID, requesterUserID, targetUserID int64) error
}

type PasswordAttemptProtector interface {
	AllowLogin(r *http.Request, identity string) (bool, time.Duration)
	RecordLoginFailure(r *http.Request, identity string)
	RecordLoginSuccess(r *http.Request, identity string)
}

type Handler struct {
	service        Service
	verifyPassword func(ctx context.Context, userID int64, password string) error
	loginProtector PasswordAttemptProtector
}

// WithPasswordVerifier requires the account password to delete the account.
func (h *Handler) WithPasswordVerifier(verify func(ctx context.Context, userID int64, password string) error) *Handler {
	h.verifyPassword = verify
	return h
}

// WithLoginProtector enforces login-style brute-force lockouts on password-protected deletion.
func (h *Handler) WithLoginProtector(protector PasswordAttemptProtector) *Handler {
	h.loginProtector = protector
	return h
}

func NewHandler(service Service) *Handler {
	return &Handler{
		service: service,
	}
}

func (h *Handler) RegisterRoutes(
	mux *http.ServeMux,
	requireAuth func(http.Handler) http.Handler,
) {
	mux.HandleFunc(
		"GET /api/v1/instance",
		h.getInstance,
	)

	mux.Handle(
		"PATCH /api/v1/servers/{serverID}",
		requireAuth(http.HandlerFunc(h.update)),
	)

	mux.Handle(
		"DELETE /api/v1/account",
		requireAuth(http.HandlerFunc(h.deleteAccount)),
	)

	mux.Handle(
		"GET /api/v1/me/servers",
		requireAuth(http.HandlerFunc(h.listForCurrentUser)),
	)

	mux.Handle(
		"GET /api/v1/servers/{serverID}/members",
		requireAuth(http.HandlerFunc(h.listMembers)),
	)

	mux.Handle(
		"PATCH /api/v1/servers/{serverID}/members/{userID}/role",
		requireAuth(http.HandlerFunc(h.updateMemberRole)),
	)

	mux.Handle(
		"GET /api/v1/servers/{serverID}/bans",
		requireAuth(http.HandlerFunc(h.listBans)),
	)

	mux.Handle(
		"DELETE /api/v1/servers/{serverID}/bans/{userID}",
		requireAuth(http.HandlerFunc(h.unbanMember)),
	)

	mux.Handle(
		"PUT /api/v1/servers/{serverID}/members/{userID}/timeout",
		requireAuth(http.HandlerFunc(h.setMemberTimeout)),
	)

	mux.Handle(
		"POST /api/v1/servers/{serverID}/bans/{userID}",
		requireAuth(http.HandlerFunc(h.banMember)),
	)
}

type instanceResponse struct {
	InstanceID      string `json:"instance_id"`
	Name            string `json:"name"`
	Initialized     bool   `json:"initialized"`
	Registration    string `json:"registration"`
	ProtocolVersion int    `json:"protocol_version"`
	CreatedAt       int64  `json:"created_at"`
}

func (h *Handler) getInstance(
	w http.ResponseWriter,
	r *http.Request,
) {
	instance, err := h.service.GetInstance(r.Context())
	if err != nil {
		log.Printf("get instance metadata: %v", err)
		httpapi.WriteError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	httpapi.WriteJSON(w, http.StatusOK, instanceResponse{
		InstanceID:      instance.ID,
		Name:            instance.Name,
		Initialized:     instance.Initialized,
		Registration:    "invite_only",
		ProtocolVersion: server.ProtocolVersion,
		CreatedAt:       instance.CreatedAt,
	})
}

type updateRequest struct {
	Name string `json:"name"`
}

type updateMemberRoleRequest struct {
	Role server.Role `json:"role"`
}

func (h *Handler) update(
	w http.ResponseWriter, r *http.Request,
) {
	userID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}

	serverID, ok := httpapi.PositiveInt64PathValue(
		w,
		r,
		"serverID",
		"server",
	)
	if !ok {
		return
	}

	var request updateRequest

	if !httpapi.DecodeJSON(w, r, &request) {
		return
	}
	updatedServer, err := h.service.Update(
		r.Context(),
		serverID,
		userID,
		server.UpdateInput{
			Name: request.Name,
		},
	)
	if err != nil {
		switch {
		case errors.Is(err, server.ErrNameRequired),
			errors.Is(err, server.ErrNameTooLong):

			httpapi.WriteError(
				w,
				http.StatusBadRequest,
				err.Error(),
			)

		case errors.Is(err, server.ErrNotFound):
			httpapi.WriteError(
				w,
				http.StatusNotFound,
				"server not found",
			)

		default:
			log.Printf("update server: %v", err)

			httpapi.WriteError(
				w,
				http.StatusInternalServerError,
				"internal server error",
			)
		}

		return
	}

	httpapi.WriteJSON(
		w,
		http.StatusOK,
		newServerResponse(updatedServer),
	)
}

func (h *Handler) deleteAccount(
	w http.ResponseWriter,
	r *http.Request,
) {
	userID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}

	if h.verifyPassword != nil {
		var request struct {
			Password string `json:"password"`
		}
		if !httpapi.DecodeJSON(w, r, &request) {
			return
		}
		identity := "password-change:" + strconv.FormatInt(userID, 10)
		if h.loginProtector != nil {
			if allowed, _ := h.loginProtector.AllowLogin(r, identity); !allowed {
				httpapi.WriteError(w, http.StatusTooManyRequests, "too many attempts; try again later")
				return
			}
		}
		if err := h.verifyPassword(r.Context(), userID, request.Password); err != nil {
			if errors.Is(err, account.ErrWrongCurrentPassword) {
				if h.loginProtector != nil {
					h.loginProtector.RecordLoginFailure(r, identity)
				}
				httpapi.WriteError(w, http.StatusForbidden, "password is incorrect")
				return
			}
			log.Printf("verify password for account deletion: %v", err)
			httpapi.WriteError(w, http.StatusInternalServerError, "internal server error")
			return
		}
		if h.loginProtector != nil {
			h.loginProtector.RecordLoginSuccess(r, identity)
		}
	}

	if err := h.service.DeleteAccount(
		r.Context(),
		userID,
	); err != nil {
		switch {
		case errors.Is(err, server.ErrMembershipNotFound):
			httpapi.WriteError(
				w,
				http.StatusNotFound,
				"active instance account not found",
			)

		case errors.Is(err, server.ErrOwnerCannotLeave):
			httpapi.WriteError(
				w,
				http.StatusConflict,
				"instance owner cannot delete their account",
			)

		default:
			log.Printf("delete instance account: %v", err)

			httpapi.WriteError(
				w,
				http.StatusInternalServerError,
				"internal server error",
			)
		}

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) listForCurrentUser(
	w http.ResponseWriter,
	r *http.Request,
) {
	userID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}

	joinedServers, err := h.service.ListByUserID(
		r.Context(),
		userID,
	)
	if err != nil {
		log.Printf(
			"list servers for user %d: %v",
			userID,
			err,
		)

		httpapi.WriteError(
			w,
			http.StatusInternalServerError,
			"internal server error",
		)
		return
	}

	httpapi.WriteJSON(
		w,
		http.StatusOK,
		newJoinedServersResponse(joinedServers),
	)
}

func (h *Handler) listMembers(
	w http.ResponseWriter,
	r *http.Request,
) {
	requesterUserID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}

	serverID, ok := httpapi.PositiveInt64PathValue(
		w,
		r,
		"serverID",
		"server",
	)
	if !ok {
		return
	}

	members, err := h.service.ListMembers(
		r.Context(),
		serverID,
		requesterUserID,
	)
	if err != nil {
		switch {
		case errors.Is(err, server.ErrMembersForbidden):
			httpapi.WriteError(
				w,
				http.StatusForbidden,
				"not allowed to view server members",
			)

		default:
			log.Printf(
				"list members for server %d: %v",
				serverID,
				err,
			)

			httpapi.WriteError(
				w,
				http.StatusInternalServerError,
				"internal server error",
			)
		}

		return
	}

	httpapi.WriteJSON(
		w,
		http.StatusOK,
		newServerMembersResponse(members),
	)
}

func (h *Handler) updateMemberRole(
	w http.ResponseWriter,
	r *http.Request,
) {
	requesterUserID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}

	serverID, ok := httpapi.PositiveInt64PathValue(
		w, r, "serverID", "server",
	)
	if !ok {
		return
	}

	targetUserID, ok := httpapi.PositiveInt64PathValue(
		w, r, "userID", "user",
	)
	if !ok {
		return
	}

	var request updateMemberRoleRequest
	if !httpapi.DecodeJSON(w, r, &request) {
		return
	}

	member, err := h.service.UpdateMemberRole(
		r.Context(),
		serverID,
		requesterUserID,
		targetUserID,
		server.UpdateMemberRoleInput{Role: request.Role},
	)
	if err != nil {
		writeManageMemberError(
			w, "update member role", serverID, err,
		)
		return
	}

	httpapi.WriteJSON(
		w,
		http.StatusOK,
		newServerMemberResponse(member),
	)
}

func (h *Handler) banMember(
	w http.ResponseWriter,
	r *http.Request,
) {
	requesterUserID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}

	serverID, ok := httpapi.PositiveInt64PathValue(
		w, r, "serverID", "server",
	)
	if !ok {
		return
	}

	targetUserID, ok := httpapi.PositiveInt64PathValue(
		w, r, "userID", "user",
	)
	if !ok {
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		if !httpapi.DecodeJSON(w, r, &body) {
			return
		}
	}

	if err := h.service.BanMemberWithReason(
		r.Context(),
		serverID,
		requesterUserID,
		targetUserID,
		body.Reason,
	); err != nil {
		writeManageMemberError(
			w, "ban member", serverID, err,
		)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func writeManageMemberError(
	w http.ResponseWriter,
	operation string,
	serverID int64,
	err error,
) {
	switch {
	case errors.Is(err, server.ErrRoleInvalid):
		httpapi.WriteError(
			w, http.StatusBadRequest, err.Error(),
		)

	case errors.Is(err, server.ErrTimeoutInvalid):
		httpapi.WriteError(w, http.StatusBadRequest, err.Error())

	case errors.Is(err, server.ErrMemberNotFound):
		httpapi.WriteError(
			w, http.StatusNotFound, "server member not found",
		)

	case errors.Is(err, server.ErrBanNotFound):
		httpapi.WriteError(w, http.StatusNotFound, "ban not found")

	case errors.Is(err, server.ErrBanReasonTooLong):
		httpapi.WriteError(w, http.StatusBadRequest, err.Error())

	case errors.Is(err, server.ErrManageMembersForbidden):
		httpapi.WriteError(
			w, http.StatusForbidden, err.Error(),
		)

	case errors.Is(err, server.ErrOwnerRoleImmutable),
		errors.Is(err, server.ErrCannotChangeOwnRole),
		errors.Is(err, server.ErrOwnerCannotBeBanned),
		errors.Is(err, server.ErrCannotBanSelf):

		httpapi.WriteError(
			w, http.StatusConflict, err.Error(),
		)

	default:
		log.Printf(
			"%s in server %d: %v",
			operation,
			serverID,
			err,
		)
		httpapi.WriteError(
			w,
			http.StatusInternalServerError,
			"internal server error",
		)
	}
}

func (h *Handler) listBans(w http.ResponseWriter, r *http.Request) {
	requesterUserID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}
	serverID, ok := httpapi.PositiveInt64PathValue(w, r, "serverID", "server")
	if !ok {
		return
	}
	bans, err := h.service.ListBans(r.Context(), serverID, requesterUserID)
	if err != nil {
		writeManageMemberError(w, "list bans", serverID, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"bans": bans})
}

func (h *Handler) unbanMember(w http.ResponseWriter, r *http.Request) {
	requesterUserID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}
	serverID, ok := httpapi.PositiveInt64PathValue(w, r, "serverID", "server")
	if !ok {
		return
	}
	targetUserID, ok := httpapi.PositiveInt64PathValue(w, r, "userID", "user")
	if !ok {
		return
	}
	if err := h.service.Unban(r.Context(), serverID, requesterUserID, targetUserID); err != nil {
		writeManageMemberError(w, "unban member", serverID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) setMemberTimeout(w http.ResponseWriter, r *http.Request) {
	requesterUserID, ok := httpapi.AuthenticatedUserID(w, r)
	if !ok {
		return
	}
	serverID, ok := httpapi.PositiveInt64PathValue(w, r, "serverID", "server")
	if !ok {
		return
	}
	targetUserID, ok := httpapi.PositiveInt64PathValue(w, r, "userID", "user")
	if !ok {
		return
	}
	var body struct {
		Until *int64 `json:"until"`
	}
	if !httpapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := h.service.SetMemberTimeout(r.Context(), serverID, requesterUserID, targetUserID, body.Until); err != nil {
		writeManageMemberError(w, "set member timeout", serverID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
