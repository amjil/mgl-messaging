package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/auth"
	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/conversation"
	"mgl-messaging/internal/message"
	"mgl-messaging/internal/realtime"
)

type Server struct {
	db            *pgxpool.Pool
	auth          *auth.Authenticator
	convSvc       *conversation.Service
	msgSvc        *message.Service
	hub           *realtime.Hub
	upgrader      websocket.Upgrader
	searchLimiter *RateLimiter
}

func NewRouter(
	db *pgxpool.Pool,
	a *auth.Authenticator,
	internalAuth *auth.InternalAuthenticator,
	convSvc *conversation.Service,
	msgSvc *message.Service,
	hub *realtime.Hub,
	allowedOrigins []string,
	maxBodyBytes int64,
) http.Handler {
	s := &Server{
		db:            db,
		auth:          a,
		convSvc:       convSvc,
		msgSvc:        msgSvc,
		hub:           hub,
		searchLimiter: NewRateLimiter(10, 20),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				if origin == "" {
					return true
				}
				return isOriginAllowed(origin, allowedOrigins)
			},
		},
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(corsMiddleware(allowedOrigins))

	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/ready", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.Ping(r.Context()); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})

	// Keep WebSocket outside HTTP request timeout middleware.
	r.Get("/ws", s.handleWebSocket)

	r.Route("/api/v1", func(r chi.Router) {
		r.Use(middleware.Timeout(15 * time.Second))
		r.Use(maxBodyMiddleware(maxBodyBytes))
		r.Use(s.auth.Middleware)
		r.Use(authorization.ExtractTokenMiddleware)

		r.Post("/ws/ticket", s.handleIssueWSTicket)

		r.Post("/conversations/direct", s.handleCreateDirect)
		r.Post("/conversations/groups", s.handleCreateGroup)
		r.Post("/conversations/channels", s.handleCreateChannel)
		r.Get("/conversations", s.handleListConversations)
		r.Get("/conversations/{conversation_id}", s.handleGetConversation)
		r.Get("/conversations/{conversation_id}/members", s.handleListMembers)
		r.Post("/conversations/{conversation_id}/members", s.handleAddMembers)
		r.Delete("/conversations/{conversation_id}/members/{user_id}", s.handleRemoveMember)
		r.Patch("/conversations/{conversation_id}/members/{user_id}/role", s.handleUpdateMemberRole)

		r.Post("/conversations/{conversation_id}/messages", s.handleSendMessage)
		r.Get("/conversations/{conversation_id}/messages", s.handleListMessages)
		r.Post("/conversations/{conversation_id}/read", s.handleMarkRead)

		r.With(middleware.Timeout(4*time.Second), s.searchRateLimit).Get("/messages/search", s.handleSearchMessages)

		r.Patch("/messages/{message_id}", s.handleEditMessage)
		r.Delete("/messages/{message_id}", s.handleRecallMessage)
		r.Post("/messages/{message_id}/attachments/{attachment_id}/grant", s.handleIssueAttachmentGrant)

		r.Get("/users/{user_id}/presence", s.handleGetPresence)
	})

	r.Route("/internal/v1", func(r chi.Router) {
		r.Use(middleware.Timeout(15 * time.Second))
		r.Use(maxBodyMiddleware(maxBodyBytes))
		r.Use(internalAuth.Middleware)

		r.Post("/conversations/channels", s.handleInternalCreateChannel)
		r.Post("/conversations/{conversation_id}/members", s.handleInternalAddMembers)
		r.Delete("/conversations/{conversation_id}/members/{user_id}", s.handleInternalRemoveMember)
		r.Post("/conversations/{conversation_id}/messages", s.handleInternalSendMessage)
	})

	return r
}

func maxBodyMiddleware(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if limit > 0 && r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func corsMiddleware(allowedOrigins []string) func(http.Handler) http.Handler {
	allowAll := hasWildcardOrigin(allowedOrigins)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" {
				w.Header().Add("Vary", "Origin")
				if allowAll {
					w.Header().Set("Access-Control-Allow-Origin", "*")
				} else if isOriginAllowed(origin, allowedOrigins) {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				}
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-App-Key, X-App-Authz")
				w.Header().Set("Access-Control-Max-Age", "600")
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func hasWildcardOrigin(allowed []string) bool {
	for _, a := range allowed {
		if a == "*" {
			return true
		}
	}
	return false
}

func isOriginAllowed(origin string, allowed []string) bool {
	for _, a := range allowed {
		if a == "*" || a == origin {
			return true
		}
	}
	return false
}

func (s *Server) handleIssueWSTicket(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	ticket, exp, err := s.auth.IssueWSTicket(p)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to issue ticket")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":     ticket,
		"expires_at": exp.Format(time.RFC3339),
	})
}

// handleWebSocket upgrades using a one-time ticket issued by POST /ws/ticket.
// Identity comes solely from the ticket-bound Principal (no ?user_id=).
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		writeErr(w, http.StatusUnauthorized, "missing ticket")
		return
	}
	p, err := s.auth.ConsumeWSTicket(ticket)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired ticket")
		return
	}
	if !s.hub.CanAccept(p.UserID) {
		writeErr(w, http.StatusTooManyRequests, realtime.ErrTooManyConnections.Error())
		return
	}

	deviceID := r.URL.Query().Get("device_id")
	if deviceID == "" {
		deviceID = uuid.NewString()
	}

	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.hub.ServeClient(ws, p, deviceID)
}

// decodeJSON maps MaxBytesError to 413 instead of a generic 400.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeErr(w, http.StatusBadRequest, "invalid json")
		return false
	}
	return true
}

func (s *Server) handleCreateDirect(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req struct {
		TargetUserID  uuid.UUID `json:"target_user_id"`
		SharingPolicy string    `json:"sharing_policy"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	convID, created, err := s.convSvc.GetOrCreateDirect(r.Context(), p, req.TargetUserID, req.SharingPolicy)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversation_id":   convID,
		"conversation_type": "direct",
		"created":           created,
	})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req struct {
		Title     string      `json:"title"`
		MemberIDs []uuid.UUID `json:"member_ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	convID, err := s.convSvc.CreateGroup(r.Context(), p, req.Title, req.MemberIDs)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"conversation_id":   convID,
		"conversation_type": "group",
	})
}

func (s *Server) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req struct {
		Title     string      `json:"title"`
		MemberIDs []uuid.UUID `json:"member_ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	convID, err := s.convSvc.CreateChannel(r.Context(), p, req.Title, req.MemberIDs)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"conversation_id":   convID,
		"conversation_type": "channel",
	})
}

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	convType := r.URL.Query().Get("type")
	var cursor *time.Time
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			cursor = &t
		}
	}

	items, err := s.convSvc.List(r.Context(), p, convType, cursor, limit)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	var nextCursor string
	if len(items) > 0 {
		nextCursor = items[len(items)-1].UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"next_cursor": nextCursor,
	})
}

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}
	conv, err := s.convSvc.Get(r.Context(), p, convID)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, conv)
}

func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}

	members, err := s.convSvc.ListMembers(r.Context(), p, convID)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": members})
}

func (s *Server) handleAddMembers(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}
	var req struct {
		UserIDs []uuid.UUID `json:"user_ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.convSvc.AddMembers(r.Context(), p, convID, req.UserIDs); err != nil {
		handleServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	targetID, err2 := uuid.Parse(chi.URLParam(r, "user_id"))
	if err != nil || err2 != nil {
		writeErr(w, http.StatusBadRequest, "invalid uuid")
		return
	}
	if err := s.convSvc.RemoveMember(r.Context(), p, convID, targetID); err != nil {
		handleServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUpdateMemberRole(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	targetID, err2 := uuid.Parse(chi.URLParam(r, "user_id"))
	if err != nil || err2 != nil {
		writeErr(w, http.StatusBadRequest, "invalid uuid")
		return
	}

	var req struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}

	if err := s.convSvc.UpdateMemberRole(r.Context(), p, convID, targetID, req.Role); err != nil {
		handleServiceErr(w, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"conversation_id": convID,
		"user_id":         targetID,
		"role":            req.Role,
	})
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}
	var req struct {
		ClientMessageID string                    `json:"client_message_id"`
		MessageType     string                    `json:"message_type"`
		Content         json.RawMessage           `json:"content"`
		ReplyTo         *uuid.UUID                `json:"reply_to"`
		Attachments     []message.AttachmentInput `json:"attachments"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	msg, err := s.msgSvc.Send(r.Context(), p, message.SendInput{
		ConversationID:  convID,
		ClientMessageID: req.ClientMessageID,
		MessageType:     req.MessageType,
		Content:         req.Content,
		ReplyTo:         req.ReplyTo,
		Attachments:     req.Attachments,
	})
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, msg)
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}
	if aroundRaw := strings.TrimSpace(r.URL.Query().Get("around")); aroundRaw != "" {
		aroundID, parseErr := uuid.Parse(aroundRaw)
		if parseErr != nil {
			writeErr(w, http.StatusBadRequest, "invalid around")
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		result, aroundErr := s.msgSvc.ListAround(r.Context(), p, convID, aroundID, limit)
		if aroundErr != nil {
			handleServiceErr(w, aroundErr)
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}

	beforeSeq, _ := strconv.ParseInt(r.URL.Query().Get("before_sequence"), 10, 64)
	afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("after_sequence"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	items, err := s.msgSvc.List(r.Context(), p, convID, beforeSeq, afterSeq, limit)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleSearchMessages(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	q := r.URL.Query()

	in := message.SearchInput{
		Query:  q.Get("q"),
		Cursor: q.Get("cursor"),
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid limit")
			return
		}
		in.Limit = limit
	}
	if raw := strings.TrimSpace(q.Get("conversation_id")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid conversation_id")
			return
		}
		in.ConversationID = &id
	}
	if raw := strings.TrimSpace(q.Get("conversation_ids")); raw != "" {
		ids, err := parseUUIDCSV(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid conversation_ids")
			return
		}
		in.ConversationIDs = ids
	}
	if raw := strings.TrimSpace(q.Get("sender_id")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid sender_id")
			return
		}
		in.SenderID = &id
	}
	if raw := strings.TrimSpace(q.Get("after")); raw != "" {
		ts, err := parseRFC3339(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid after")
			return
		}
		in.After = &ts
	}
	if raw := strings.TrimSpace(q.Get("before")); raw != "" {
		ts, err := parseRFC3339(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid before")
			return
		}
		in.Before = &ts
	}

	result, err := s.msgSvc.Search(r.Context(), p, in)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func parseUUIDCSV(raw string) ([]uuid.UUID, error) {
	parts := strings.Split(raw, ",")
	out := make([]uuid.UUID, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := uuid.Parse(part)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, errors.New("empty conversation_ids")
	}
	return out, nil
}

func parseRFC3339(raw string) (time.Time, error) {
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	msgID, err := uuid.Parse(chi.URLParam(r, "message_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid message_id")
		return
	}
	var req struct {
		Content json.RawMessage `json:"content"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	msg, err := s.msgSvc.Edit(r.Context(), p, msgID, req.Content)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, msg)
}

func (s *Server) handleRecallMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	msgID, err := uuid.Parse(chi.URLParam(r, "message_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid message_id")
		return
	}
	if err := s.msgSvc.Recall(r.Context(), p, msgID); err != nil {
		handleServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleIssueAttachmentGrant(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	msgID, err := uuid.Parse(chi.URLParam(r, "message_id"))
	attID, err2 := uuid.Parse(chi.URLParam(r, "attachment_id"))
	if err != nil || err2 != nil {
		writeErr(w, http.StatusBadRequest, "invalid uuid")
		return
	}

	variant := r.URL.Query().Get("variant")
	grantResp, err := s.msgSvc.IssueAttachmentGrant(r.Context(), p, msgID, attID, variant)
	if err != nil {
		handleServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, grantResp)
}

func (s *Server) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}
	var req struct {
		LastReadSequence int64 `json:"last_read_sequence"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.msgSvc.MarkRead(r.Context(), p, convID, req.LastReadSequence); err != nil {
		handleServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetPresence(w http.ResponseWriter, r *http.Request) {
	userID, err := uuid.Parse(chi.URLParam(r, "user_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid user_id")
		return
	}
	presence, err := s.hub.GetPresence(r.Context(), userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to load presence")
		return
	}
	writeJSON(w, http.StatusOK, presence)
}

func handleServiceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, conversation.ErrInvalidInput), errors.Is(err, message.ErrInvalidInput), errors.Is(err, message.ErrShortQueryNeedsScope):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, message.ErrSearchTimeout):
		writeErr(w, http.StatusGatewayTimeout, err.Error())
	case errors.Is(err, conversation.ErrLimitExceeded):
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, conversation.ErrOwnerMustTransfer):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, conversation.ErrForbidden),
		errors.Is(err, message.ErrForbidden),
		errors.Is(err, message.ErrRecallWindowExpired),
		errors.Is(err, message.ErrInvalidAttachment),
		errors.Is(err, authorization.ErrForbidden):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, conversation.ErrNotFound), errors.Is(err, message.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, message.ErrStorageUnavailable):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "internal server error")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
