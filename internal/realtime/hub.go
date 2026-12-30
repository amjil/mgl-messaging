package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"

	"mgl-messaging/internal/authorization"
	"mgl-messaging/internal/message"
	"mgl-messaging/internal/model"
)

var ErrTooManyConnections = errors.New("too many active connections for user")

type Hub struct {
	db              *pgxpool.Pool
	msgSvc          *message.Service
	heartbeat       time.Duration
	timeout         time.Duration
	maxMsgSize      int64
	maxSendQueue    int
	maxConnsPerUser int

	mu       sync.RWMutex
	conns    map[uuid.UUID]map[uuid.UUID]*Client // user_id -> connection_id -> Client
	closed   bool
	activeWG sync.WaitGroup
}

type Client struct {
	ConnID    uuid.UUID
	DeviceID  string
	Principal model.Principal
	ws        *websocket.Conn
	send      chan []byte
}

func NewHub(
	db *pgxpool.Pool,
	heartbeat, timeout time.Duration,
	maxMsgSize int64,
	maxSendQueue, maxConnsPerUser int,
) *Hub {
	return &Hub{
		db:              db,
		heartbeat:       heartbeat,
		timeout:         timeout,
		maxMsgSize:      maxMsgSize,
		maxSendQueue:    maxSendQueue,
		maxConnsPerUser: maxConnsPerUser,
		conns:           make(map[uuid.UUID]map[uuid.UUID]*Client),
	}
}

// BindMessageService breaks the circular dependency between Hub and message.Service.
func (h *Hub) BindMessageService(svc *message.Service) {
	h.msgSvc = svc
}

// CanAccept performs a fast pre-upgrade check before consuming WS upgrade resources.
func (h *Hub) CanAccept(userID uuid.UUID) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.closed {
		return false
	}
	if h.maxConnsPerUser <= 0 {
		return true
	}
	return len(h.conns[userID]) < h.maxConnsPerUser
}

func (h *Hub) ServeClient(ws *websocket.Conn, p model.Principal, deviceID string) {
	c := &Client{
		ConnID:    uuid.New(),
		DeviceID:  deviceID,
		Principal: p,
		ws:        ws,
		send:      make(chan []byte, h.maxSendQueue),
	}

	if err := h.register(c); err != nil {
		// Reject cleanly with policy violation close frame if concurrent upgrades exceeded limit.
		_ = ws.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, err.Error()),
			time.Now().Add(2*time.Second),
		)
		_ = ws.Close()
		return
	}
	defer h.unregister(c)

	h.enqueue(c, model.WSFrame{
		Type: "connection.ready",
		Data: map[string]any{
			"connection_id": c.ConnID,
			"user_id":       p.UserID,
			"server_time":   time.Now().UTC().Format(time.RFC3339),
		},
	})

	done := make(chan struct{})
	go h.writePump(c, done)
	h.readPump(c)
	close(done)
}

func (h *Hub) register(c *Client) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("server shutting down")
	}
	userConns := h.conns[c.Principal.UserID]
	if h.maxConnsPerUser > 0 && len(userConns) >= h.maxConnsPerUser {
		h.mu.Unlock()
		return ErrTooManyConnections
	}
	wasOffline := len(userConns) == 0
	if userConns == nil {
		userConns = make(map[uuid.UUID]*Client)
		h.conns[c.Principal.UserID] = userConns
	}
	userConns[c.ConnID] = c
	h.activeWG.Add(1)
	h.mu.Unlock()

	if wasOffline {
		h.updatePresence(c.Principal.UserID, "online")
	}
	return nil
}

func (h *Hub) unregister(c *Client) {
	defer h.activeWG.Done()

	h.mu.Lock()
	var wentOffline bool
	if userConns, ok := h.conns[c.Principal.UserID]; ok {
		delete(userConns, c.ConnID)
		if len(userConns) == 0 {
			delete(h.conns, c.Principal.UserID)
			wentOffline = true
		}
	}
	h.mu.Unlock()

	_ = c.ws.Close()
	if wentOffline {
		h.updatePresence(c.Principal.UserID, "offline")
	}
}

// CloseAll sends a GoingAway close frame to every active socket and waits up to timeout
// for unregister / presence updates to drain before the database pool closes.
func (h *Hub) CloseAll(timeout time.Duration) {
	h.mu.Lock()
	h.closed = true
	targets := make([]*Client, 0)
	for _, userConns := range h.conns {
		for _, c := range userConns {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()

	closeMsg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "server shutting down")
	for _, c := range targets {
		_ = c.ws.WriteControl(websocket.CloseMessage, closeMsg, time.Now().Add(time.Second))
		_ = c.ws.Close()
	}

	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	done := make(chan struct{})
	go func() {
		h.activeWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// DisconnectUser forcefully closes all active WebSocket connections for userID.
func (h *Hub) DisconnectUser(userID uuid.UUID, reason string) int {
	h.mu.RLock()
	userConns := h.conns[userID]
	targets := make([]*Client, 0, len(userConns))
	for _, c := range userConns {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	if len(targets) == 0 {
		return 0
	}

	closeMsg := websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason)
	for _, c := range targets {
		_ = c.ws.WriteControl(websocket.CloseMessage, closeMsg, time.Now().Add(2*time.Second))
		_ = c.ws.Close()
	}
	return len(targets)
}

// DispatchToUsers delivers realtime frames to all authorized devices of target users.
func (h *Hub) DispatchToUsers(userIDs []uuid.UUID, appScope, sharingPolicy string, frame model.WSFrame) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, uid := range userIDs {
		for _, c := range h.conns[uid] {
			if sharingPolicy != "shared" && c.Principal.AppKey != appScope {
				continue
			}
			select {
			case c.send <- raw:
			default:
				// Slow client protection: close connection so client reconnects and syncs via REST.
				_ = c.ws.Close()
			}
		}
	}
}

func (h *Hub) GetPresence(ctx context.Context, userID uuid.UUID) (*model.Presence, error) {
	h.mu.RLock()
	online := len(h.conns[userID]) > 0
	h.mu.RUnlock()

	if online {
		return &model.Presence{UserID: userID, Status: "online"}, nil
	}

	// Single-instance truth: no active socket in memory always means offline.
	p := &model.Presence{
		UserID: userID,
		Status: "offline",
	}
	_ = h.db.QueryRow(ctx,
		`SELECT last_seen_at FROM user_presence WHERE user_id = $1`,
		userID,
	).Scan(&p.LastSeenAt)
	return p, nil
}

func (h *Hub) updatePresence(userID uuid.UUID, status string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := h.db.Exec(ctx, `
		INSERT INTO user_presence (user_id, status, last_seen_at, updated_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (user_id)
		DO UPDATE SET status = EXCLUDED.status, last_seen_at = NOW(), updated_at = NOW()
	`, userID, status)
	if err != nil {
		slog.Warn("failed to update user presence", "user_id", userID, "err", err)
	}
}

func (h *Hub) enqueue(c *Client, frame model.WSFrame) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	select {
	case c.send <- raw:
	default:
		_ = c.ws.Close()
	}
}

func (h *Hub) readPump(c *Client) {
	c.ws.SetReadLimit(h.maxMsgSize)
	_ = c.ws.SetReadDeadline(time.Now().Add(h.timeout))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(h.timeout))
	})

	for {
		_, payload, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		// Refresh read deadline on any valid inbound client frame.
		_ = c.ws.SetReadDeadline(time.Now().Add(h.timeout))
		h.handleInbound(c, payload)
	}
}

func (h *Hub) writePump(c *Client, done <-chan struct{}) {
	ticker := time.NewTicker(h.heartbeat)
	defer ticker.Stop()

	for {
		select {
		case msg := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-done:
			return
		}
	}
}

func (h *Hub) handleInbound(c *Client, raw []byte) {
	var env struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}

	// Fast-path application-level heartbeat without allocating a DB timeout context.
	if env.Type == "ping" {
		var req struct {
			TS int64 `json:"ts"`
		}
		_ = json.Unmarshal(env.Data, &req)
		h.enqueue(c, model.WSFrame{
			Type: "pong",
			Data: map[string]any{
				"ts":          req.TS,
				"server_time": time.Now().UTC().Format(time.RFC3339),
			},
		})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch env.Type {
	case "message.send":
		var req struct {
			ConversationID  uuid.UUID                 `json:"conversation_id"`
			ClientMessageID string                    `json:"client_message_id"`
			MessageType     string                    `json:"message_type"`
			Content         json.RawMessage           `json:"content"`
			ReplyTo         *uuid.UUID                `json:"reply_to"`
			Attachments     []message.AttachmentInput `json:"attachments"`
			AuthzToken      string                    `json:"authz_token"`
		}
		if err := json.Unmarshal(env.Data, &req); err != nil {
			h.sendError(c, "invalid message.send payload", "", true)
			return
		}
		if req.AuthzToken != "" {
			ctx = authorization.WithToken(ctx, req.AuthzToken)
		}
		msg, err := h.msgSvc.Send(ctx, c.Principal, message.SendInput{
			ConversationID:  req.ConversationID,
			ClientMessageID: req.ClientMessageID,
			MessageType:     req.MessageType,
			Content:         req.Content,
			ReplyTo:         req.ReplyTo,
			Attachments:     req.Attachments,
		})
		if err != nil {
			h.sendError(c, err.Error(), req.ClientMessageID, isPermanentMessageErr(err))
			return
		}
		h.enqueue(c, model.WSFrame{
			Type: "message.ack",
			Data: map[string]any{
				"message_id":        msg.MessageID,
				"conversation_id":   msg.ConversationID,
				"sequence":          msg.Sequence,
				"client_message_id": msg.ClientMessageID,
				"attachments":       msg.Attachments,
			},
		})

	case "message.delivered":
		var req struct {
			ConversationID        uuid.UUID `json:"conversation_id"`
			LastDeliveredSequence int64     `json:"last_delivered_sequence"`
		}
		if json.Unmarshal(env.Data, &req) == nil {
			_ = h.msgSvc.MarkDelivered(ctx, c.Principal, req.ConversationID, req.LastDeliveredSequence)
		}

	case "message.read":
		var req struct {
			ConversationID   uuid.UUID `json:"conversation_id"`
			LastReadSequence int64     `json:"last_read_sequence"`
		}
		if json.Unmarshal(env.Data, &req) == nil {
			_ = h.msgSvc.MarkRead(ctx, c.Principal, req.ConversationID, req.LastReadSequence)
		}
	}
}

func (h *Hub) sendError(c *Client, msg, clientMessageID string, permanent bool) {
	data := map[string]any{
		"message":   msg,
		"permanent": permanent,
	}
	if clientMessageID != "" {
		data["client_message_id"] = clientMessageID
	}
	h.enqueue(c, model.WSFrame{
		Type: "error",
		Data: data,
	})
}

func isPermanentMessageErr(err error) bool {
	return errors.Is(err, message.ErrForbidden) ||
		errors.Is(err, message.ErrInvalidInput) ||
		errors.Is(err, message.ErrNotFound) ||
		errors.Is(err, authorization.ErrForbidden)
}
