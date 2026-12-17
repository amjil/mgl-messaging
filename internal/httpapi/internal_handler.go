package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"mgl-messaging/internal/auth"
	"mgl-messaging/internal/message"
)

func (s *Server) handleInternalCreateChannel(w http.ResponseWriter, r *http.Request) {
	caller, _ := auth.InternalCallerFromContext(r.Context())
	var req struct {
		CreatedBy uuid.UUID   `json:"created_by"`
		Title     string      `json:"title"`
		MemberIDs []uuid.UUID `json:"member_ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}

	convID, err := s.convSvc.CreateChannelInternal(
		r.Context(),
		caller.AppKey,
		req.CreatedBy,
		req.Title,
		req.MemberIDs,
	)
	if err != nil {
		handleServiceErr(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"conversation_id":   convID,
		"conversation_type": "channel",
		"app_scope":         caller.AppKey,
	})
}

func (s *Server) handleInternalAddMembers(w http.ResponseWriter, r *http.Request) {
	caller, _ := auth.InternalCallerFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}

	var req struct {
		ActorID uuid.UUID   `json:"actor_id"`
		UserIDs []uuid.UUID `json:"user_ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}

	if err := s.convSvc.AddMembersInternal(r.Context(), caller.AppKey, convID, req.ActorID, req.UserIDs); err != nil {
		handleServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInternalRemoveMember(w http.ResponseWriter, r *http.Request) {
	caller, _ := auth.InternalCallerFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	targetID, err2 := uuid.Parse(chi.URLParam(r, "user_id"))
	if err != nil || err2 != nil {
		writeErr(w, http.StatusBadRequest, "invalid uuid")
		return
	}

	var actorID uuid.UUID
	if raw := r.URL.Query().Get("actor_id"); raw != "" {
		if parsed, parseErr := uuid.Parse(raw); parseErr == nil {
			actorID = parsed
		}
	}
	reason := r.URL.Query().Get("reason")

	if err := s.convSvc.RemoveMemberInternal(r.Context(), caller.AppKey, convID, targetID, actorID, reason); err != nil {
		handleServiceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleInternalSendMessage(w http.ResponseWriter, r *http.Request) {
	caller, _ := auth.InternalCallerFromContext(r.Context())
	convID, err := uuid.Parse(chi.URLParam(r, "conversation_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid conversation_id")
		return
	}

	var req struct {
		SenderID        uuid.UUID       `json:"sender_id"`
		ClientMessageID string          `json:"client_message_id"`
		MessageType     string          `json:"message_type"`
		Content         json.RawMessage `json:"content"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}

	msg, err := s.msgSvc.SendSystem(r.Context(), caller.AppKey, message.SendSystemInput{
		ConversationID:  convID,
		SenderID:        req.SenderID,
		ClientMessageID: req.ClientMessageID,
		MessageType:     req.MessageType,
		Content:         req.Content,
	})
	if err != nil {
		handleServiceErr(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, msg)
}
