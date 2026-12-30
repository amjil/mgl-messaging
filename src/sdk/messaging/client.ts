import type {
  Attachment,
  AttachmentGrant,
  AuthzTokenRequest,
  Conversation,
  ConversationMember,
  ConnectionState,
  MemberAddedEvent,
  MemberRemovedEvent,
  MemberRole,
  MemberRoleUpdatedEvent,
  Message,
  MessageAroundResult,
  MessageSearchParams,
  MessageSearchResult,
  MessagingClientOptions,
  Presence,
  SendMessagePayload,
  SharingPolicy,
  WSFrame,
  WSTicketResponse,
} from './types';

type EventHandler<T = unknown> = (payload: T) => void;

export class MessagingError extends Error {
  readonly permanent: boolean;

  constructor(message: string, permanent = false) {
    super(message);
    this.name = 'MessagingError';
    this.permanent = permanent;
  }
}

export interface MessagingEventMap {
  stateChange: ConnectionState;
  ready: { connection_id: string; user_id: string; server_time: string; isReconnect: boolean };
  messageNew: Message;
  messageUpdated: Message;
  messageDeleted: { message_id: string; conversation_id: string; deleted_at: string };
  memberAdded: MemberAddedEvent;
  memberRemoved: MemberRemovedEvent;
  memberRoleUpdated: MemberRoleUpdatedEvent;
  error: { message: string; client_message_id?: string; permanent?: boolean };
}

interface PendingAck {
  resolve: (ack: {
    message_id: string;
    conversation_id: string;
    sequence: number;
    attachments?: Attachment[];
  }) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

export class MessagingClient {
  private readonly baseUrl: string;
  private readonly wsUrl: string;
  private readonly appKey: string;
  private readonly getToken: () => string | Promise<string>;
  private readonly getAuthzToken?: MessagingClientOptions['getAuthzToken'];
  private readonly deviceId: string;
  private readonly heartbeatIntervalMs: number;
  private readonly heartbeatTimeoutMs: number;
  private readonly maxReconnectDelayMs: number;

  private ws: WebSocket | null = null;
  private state: ConnectionState = 'disconnected';
  private shouldReconnect = false;
  private hasConnectedOnce = false;
  private connectSeq = 0;
  private reconnectAttempts = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private heartbeatTimer: ReturnType<typeof setInterval> | null = null;
  private pongTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingAcks = new Map<string, PendingAck>();
  private listeners = new Map<keyof MessagingEventMap, Set<EventHandler<never>>>();

  private boundOnlineHandler: () => void;
  private boundVisibilityHandler: () => void;

  constructor(options: MessagingClientOptions) {
    this.baseUrl = options.baseUrl.replace(/\/+$/, '');
    this.wsUrl = this.baseUrl.replace(/^http/, 'ws') + '/ws';
    this.appKey = options.appKey;
    this.getToken = options.getToken;
    this.getAuthzToken = options.getAuthzToken;
    this.deviceId = options.deviceId || this.loadOrCreateDeviceId();
    this.heartbeatIntervalMs = options.heartbeatIntervalMs ?? 25_000;
    this.heartbeatTimeoutMs = options.heartbeatTimeoutMs ?? 10_000;
    this.maxReconnectDelayMs = options.maxReconnectDelayMs ?? 30_000;

    this.boundOnlineHandler = () => {
      if (this.shouldReconnect && this.state !== 'connected') {
        this.reconnectNow();
      }
    };
    this.boundVisibilityHandler = () => {
      if (document.visibilityState !== 'visible' || !this.shouldReconnect) return;
      if (this.ws?.readyState === WebSocket.OPEN) {
        // Probe immediately on tab resume to catch half-open sockets after OS sleep.
        this.sendPing();
      } else {
        this.reconnectNow();
      }
    };
  }

  // ---------- Event Subscription ----------

  on<K extends keyof MessagingEventMap>(event: K, handler: EventHandler<MessagingEventMap[K]>): () => void {
    let set = this.listeners.get(event);
    if (!set) {
      set = new Set();
      this.listeners.set(event, set);
    }
    set.add(handler as EventHandler<never>);
    return () => set?.delete(handler as EventHandler<never>);
  }

  private emit<K extends keyof MessagingEventMap>(event: K, payload: MessagingEventMap[K]): void {
    this.listeners.get(event)?.forEach((fn) => (fn as EventHandler<MessagingEventMap[K]>)(payload));
  }

  private setState(next: ConnectionState): void {
    if (this.state !== next) {
      this.state = next;
      this.emit('stateChange', next);
    }
  }

  // ---------- WebSocket Lifecycle & Zombie Detection ----------

  async connect(): Promise<void> {
    if (this.ws && (this.ws.readyState === WebSocket.OPEN || this.ws.readyState === WebSocket.CONNECTING)) {
      return;
    }

    this.shouldReconnect = true;
    this.attachBrowserListeners();
    await this.openSocket();
  }

  disconnect(): void {
    this.shouldReconnect = false;
    this.connectSeq += 1;
    this.detachBrowserListeners();
    this.clearTimers();
    this.rejectAllPendingAcks(new Error('client disconnected'));
    this.closeCurrentSocket(1000, 'client disconnect');
    this.setState('disconnected');
  }

  private async openSocket(): Promise<void> {
    const seq = ++this.connectSeq;
    this.clearTimers();
    this.setState(this.hasConnectedOnce ? 'reconnecting' : 'connecting');

    try {
      // Exchange short-lived single-use WS ticket before upgrading.
      const { ticket } = await this.request<WSTicketResponse>('POST', '/api/v1/ws/ticket');
      // Abort if disconnect() or a newer reconnectNow() superseded this attempt.
      if (!this.shouldReconnect || seq !== this.connectSeq) return;

      const url = `${this.wsUrl}?ticket=${encodeURIComponent(ticket)}&device_id=${encodeURIComponent(this.deviceId)}`;
      const ws = new WebSocket(url);
      this.ws = ws;

      ws.onmessage = (ev) => this.handleFrame(ev.data);
      ws.onerror = () => {
        // Let onclose drive the reconnect flow uniformly.
      };
      ws.onclose = () => {
        if (this.ws !== ws) return;
        this.ws = null;
        this.stopHeartbeat();
        this.rejectAllPendingAcks(new Error('websocket closed'));
        if (this.shouldReconnect) {
          this.scheduleReconnect();
        } else {
          this.setState('disconnected');
        }
      };
    } catch {
      if (this.shouldReconnect && seq === this.connectSeq) {
        this.scheduleReconnect();
      }
    }
  }

  private handleFrame(raw: string): void {
    let frame: WSFrame;
    try {
      frame = JSON.parse(raw) as WSFrame;
    } catch {
      return;
    }

    // Any valid server frame proves the connection is alive; cancel pending pong timeout.
    this.clearPongTimer();

    switch (frame.type) {
      case 'connection.ready': {
        const data = frame.data as { connection_id: string; user_id: string; server_time: string };
        const isReconnect = this.hasConnectedOnce;
        this.hasConnectedOnce = true;
        this.reconnectAttempts = 0;
        this.setState('connected');
        this.startHeartbeat();
        this.emit('ready', { ...data, isReconnect });
        break;
      }

      case 'pong':
        // Keepalive acknowledged; pongTimer already cleared above.
        break;

      case 'message.ack': {
        const ack = frame.data as {
          message_id: string;
          conversation_id: string;
          sequence: number;
          client_message_id?: string;
          attachments?: Attachment[];
        };
        if (ack.client_message_id) {
          const pending = this.pendingAcks.get(ack.client_message_id);
          if (pending) {
            clearTimeout(pending.timer);
            this.pendingAcks.delete(ack.client_message_id);
            pending.resolve(ack);
          }
        }
        break;
      }

      case 'message.new': {
        const msg = frame.data as Message;
        this.emit('messageNew', msg);
        // Send delivered cursor confirmation per spec 8.6.
        this.sendRawFrame({
          type: 'message.delivered',
          data: {
            conversation_id: msg.conversation_id,
            last_delivered_sequence: msg.sequence,
          },
        });
        break;
      }

      case 'message.updated':
        this.emit('messageUpdated', frame.data as Message);
        break;

      case 'message.deleted':
        this.emit('messageDeleted', frame.data as { message_id: string; conversation_id: string; deleted_at: string });
        break;

      case 'conversation.member_added':
        this.emit('memberAdded', frame.data as MemberAddedEvent);
        break;

      case 'conversation.member_removed':
        this.emit('memberRemoved', frame.data as MemberRemovedEvent);
        break;

      case 'conversation.member_role_updated':
        this.emit('memberRoleUpdated', frame.data as MemberRoleUpdatedEvent);
        break;

      case 'error': {
        const errData = frame.data as {
          message: string;
          client_message_id?: string;
          permanent?: boolean;
        };
        if (errData.client_message_id) {
          const pending = this.pendingAcks.get(errData.client_message_id);
          if (pending) {
            clearTimeout(pending.timer);
            this.pendingAcks.delete(errData.client_message_id);
            pending.reject(new MessagingError(errData.message, Boolean(errData.permanent)));
          }
        }
        this.emit('error', errData);
        break;
      }
    }
  }

  private startHeartbeat(): void {
    this.stopHeartbeat();
    this.heartbeatTimer = setInterval(() => {
      this.sendPing();
    }, this.heartbeatIntervalMs);
  }

  private sendPing(): void {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) {
      this.reconnectNow();
      return;
    }
    // Avoid stacking duplicate pong timers if a probe is already in flight.
    if (this.pongTimer) {
      return;
    }

    const activeWs = this.ws;
    const sent = this.sendRawFrame({ type: 'ping', data: { ts: Date.now() } });
    if (!sent) {
      this.reconnectNow();
      return;
    }

    this.pongTimer = setTimeout(() => {
      this.pongTimer = null;
      // Treat the socket as a zombie if no pong or server frame arrived within timeout.
      if (this.ws === activeWs && this.shouldReconnect) {
        this.reconnectNow('pong timeout');
      }
    }, this.heartbeatTimeoutMs);
  }

  private clearPongTimer(): void {
    if (this.pongTimer) {
      clearTimeout(this.pongTimer);
      this.pongTimer = null;
    }
  }

  private stopHeartbeat(): void {
    this.clearPongTimer();
    if (this.heartbeatTimer) {
      clearInterval(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }
  }

  private scheduleReconnect(): void {
    this.setState('reconnecting');
    const baseDelay = Math.min(1000 * Math.pow(2, this.reconnectAttempts), this.maxReconnectDelayMs);
    const jitter = Math.floor(Math.random() * 500);
    this.reconnectAttempts += 1;

    this.reconnectTimer = setTimeout(() => {
      void this.openSocket();
    }, baseDelay + jitter);
  }

  private reconnectNow(reason = 'manual reconnect'): void {
    this.clearTimers();
    this.reconnectAttempts = 0;
    this.rejectAllPendingAcks(new Error(`websocket reconnecting: ${reason}`));
    this.closeCurrentSocket(4000, reason);
    void this.openSocket();
  }

  private closeCurrentSocket(code?: number, reason?: string): void {
    const oldWs = this.ws;
    this.ws = null;
    if (!oldWs) return;

    // Detach handlers first so async onclose does not interfere with a newly opened socket.
    oldWs.onopen = null;
    oldWs.onmessage = null;
    oldWs.onerror = null;
    oldWs.onclose = null;
    try {
      oldWs.close(code, reason);
    } catch {
      // Ignore close errors on already-broken sockets.
    }
  }

  private clearTimers(): void {
    this.stopHeartbeat();
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private sendRawFrame(frame: WSFrame): boolean {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) {
      return false;
    }
    try {
      this.ws.send(JSON.stringify(frame));
      return true;
    } catch {
      return false;
    }
  }

  // ---------- REST + Messaging Operations ----------

  async createDirect(targetUserId: string, sharingPolicy: SharingPolicy = 'shared') {
    const authz = await this.resolveAuthz({ action: 'direct.create', targetUserId });
    return this.request<{ conversation_id: string; conversation_type: 'direct'; created: boolean }>(
      'POST',
      '/api/v1/conversations/direct',
      { target_user_id: targetUserId, sharing_policy: sharingPolicy },
      authz,
    );
  }

  async createGroup(title: string, memberIds: string[]) {
    return this.request<{ conversation_id: string; conversation_type: 'group' }>(
      'POST',
      '/api/v1/conversations/groups',
      { title, member_ids: memberIds },
    );
  }

  async createChannel(title: string, memberIds: string[]) {
    const authz = await this.resolveAuthz({ action: 'channel.create' });
    return this.request<{ conversation_id: string; conversation_type: 'channel' }>(
      'POST',
      '/api/v1/conversations/channels',
      { title, member_ids: memberIds },
      authz,
    );
  }

  async listConversations(params?: { limit?: number; cursor?: string; type?: string }) {
    const qs = new URLSearchParams();
    if (params?.limit) qs.set('limit', String(params.limit));
    if (params?.cursor) qs.set('cursor', params.cursor);
    if (params?.type) qs.set('type', params.type);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return this.request<{ items: Conversation[]; next_cursor: string }>('GET', `/api/v1/conversations${suffix}`);
  }

  async listMembers(conversationId: string): Promise<ConversationMember[]> {
    const res = await this.request<{ items: ConversationMember[] }>(
      'GET',
      `/api/v1/conversations/${conversationId}/members`,
    );
    return res.items ?? [];
  }

  async addMembers(conversationId: string, userIds: string[]): Promise<void> {
    await this.request<void>('POST', `/api/v1/conversations/${conversationId}/members`, {
      user_ids: userIds,
    });
  }

  async removeMember(conversationId: string, userId: string): Promise<void> {
    await this.request<void>('DELETE', `/api/v1/conversations/${conversationId}/members/${userId}`);
  }

  async updateMemberRole(
    conversationId: string,
    userId: string,
    role: MemberRole,
  ): Promise<{ conversation_id: string; user_id: string; role: MemberRole }> {
    return this.request<{ conversation_id: string; user_id: string; role: MemberRole }>(
      'PATCH',
      `/api/v1/conversations/${conversationId}/members/${userId}/role`,
      { role },
    );
  }

  async listMessages(
    conversationId: string,
    params?: { before_sequence?: number; after_sequence?: number; around?: string; limit?: number },
  ): Promise<Message[]> {
    const authz = await this.resolveAuthz({ action: 'message.read', conversationId });
    const qs = new URLSearchParams();
    if (params?.before_sequence) qs.set('before_sequence', String(params.before_sequence));
    if (params?.after_sequence) qs.set('after_sequence', String(params.after_sequence));
    if (params?.around) qs.set('around', params.around);
    if (params?.limit) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await this.request<{ items: Message[] }>(
      'GET',
      `/api/v1/conversations/${conversationId}/messages${suffix}`,
      undefined,
      authz,
    );
    return res.items ?? [];
  }

  async listMessagesAround(
    conversationId: string,
    messageId: string,
    limit = 40,
  ): Promise<MessageAroundResult> {
    const authz = await this.resolveAuthz({ action: 'message.read', conversationId });
    const qs = new URLSearchParams();
    qs.set('around', messageId);
    qs.set('limit', String(limit));
    return this.request<MessageAroundResult>(
      'GET',
      `/api/v1/conversations/${conversationId}/messages?${qs.toString()}`,
      undefined,
      authz,
    );
  }

  async searchMessages(
    params: MessageSearchParams,
    opts?: { signal?: AbortSignal },
  ): Promise<MessageSearchResult> {
    const authz = params.conversation_id
      ? await this.resolveAuthz({ action: 'message.read', conversationId: params.conversation_id })
      : undefined;
    const qs = new URLSearchParams();
    qs.set('q', params.q);
    if (params.conversation_id) qs.set('conversation_id', params.conversation_id);
    if (params.conversation_ids?.length) qs.set('conversation_ids', params.conversation_ids.join(','));
    if (params.sender_id) qs.set('sender_id', params.sender_id);
    if (params.after) qs.set('after', params.after);
    if (params.before) qs.set('before', params.before);
    if (params.limit) qs.set('limit', String(params.limit));
    if (params.cursor) qs.set('cursor', params.cursor);
    return this.request<MessageSearchResult>(
      'GET',
      `/api/v1/messages/search?${qs.toString()}`,
      undefined,
      authz,
      opts?.signal,
    );
  }

  /**
   * Loops through GET /messages?after_sequence=... until all missed messages are fetched.
   */
  async syncMissedMessages(conversationId: string, afterSequence: number, pageSize = 100): Promise<Message[]> {
    const collected: Message[] = [];
    let cursor = afterSequence;

    while (true) {
      const batch = await this.listMessages(conversationId, {
        after_sequence: cursor,
        limit: pageSize,
      });
      if (batch.length === 0) break;

      collected.push(...batch);
      cursor = batch[batch.length - 1].sequence;
      if (batch.length < pageSize) break;
    }
    return collected;
  }

  /**
   * Sends via WebSocket when connected; falls back to REST with the same client_message_id for idempotency.
   */
  async sendMessage(payload: SendMessagePayload): Promise<{
    message_id: string;
    conversation_id: string;
    sequence: number;
    attachments?: Attachment[];
  }> {
    const authz = await this.resolveAuthz({
      action: 'message.send',
      conversationId: payload.conversation_id,
    });
    const clientMsgId = payload.client_message_id || this.generateUUID();
    const body = {
      client_message_id: clientMsgId,
      message_type: payload.message_type,
      content: payload.content,
      reply_to: payload.reply_to ?? null,
      attachments: payload.attachments ?? [],
    };

    if (this.ws && this.ws.readyState === WebSocket.OPEN) {
      try {
        return await this.sendViaWS(payload.conversation_id, body, authz);
      } catch (err) {
        // Do not retry via REST if server explicitly rejected the message permanently.
        if (err instanceof MessagingError && err.permanent) {
          throw err;
        }
        // Fallback to REST with identical client_message_id so server deduplicates safely.
      }
    }

    const msg = await this.request<Message>(
      'POST',
      `/api/v1/conversations/${payload.conversation_id}/messages`,
      body,
      authz,
    );
    return {
      message_id: msg.message_id,
      conversation_id: msg.conversation_id,
      sequence: msg.sequence,
      attachments: msg.attachments,
    };
  }

  private sendViaWS(
    conversationId: string,
    body: {
      client_message_id: string;
      message_type: string;
      content: Record<string, unknown>;
      reply_to: string | null;
      attachments: SendMessagePayload['attachments'];
    },
    authzToken?: string,
  ): Promise<{
    message_id: string;
    conversation_id: string;
    sequence: number;
    attachments?: Attachment[];
  }> {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pendingAcks.delete(body.client_message_id);
        reject(new Error('ws message.ack timeout'));
      }, 8_000);

      this.pendingAcks.set(body.client_message_id, { resolve, reject, timer });
      const sent = this.sendRawFrame({
        type: 'message.send',
        data: {
          conversation_id: conversationId,
          ...body,
          ...(authzToken ? { authz_token: authzToken } : {}),
        },
      });
      if (!sent) {
        clearTimeout(timer);
        this.pendingAcks.delete(body.client_message_id);
        reject(new Error('ws not open'));
      }
    });
  }

  async editMessage(messageId: string, content: Record<string, unknown>): Promise<Message> {
    return this.request<Message>('PATCH', `/api/v1/messages/${messageId}`, { content });
  }

  async recallMessage(messageId: string): Promise<void> {
    await this.request<void>('DELETE', `/api/v1/messages/${messageId}`);
  }

  async getAttachmentGrant(
    messageId: string,
    attachmentId: string,
    variant?: 'medium' | 'thumbnail',
  ): Promise<AttachmentGrant> {
    const qs = variant ? `?variant=${encodeURIComponent(variant)}` : '';
    return this.request<AttachmentGrant>(
      'POST',
      `/api/v1/messages/${messageId}/attachments/${attachmentId}/grant${qs}`,
    );
  }

  async markRead(conversationId: string, lastReadSequence: number): Promise<void> {
    if (
      this.sendRawFrame({
        type: 'message.read',
        data: { conversation_id: conversationId, last_read_sequence: lastReadSequence },
      })
    ) {
      return;
    }
    await this.request<void>('POST', `/api/v1/conversations/${conversationId}/read`, {
      last_read_sequence: lastReadSequence,
    });
  }

  async getPresence(userId: string): Promise<Presence> {
    return this.request<Presence>('GET', `/api/v1/users/${userId}/presence`);
  }

  // ---------- Internal Helpers ----------

  private async request<T>(
    method: string,
    path: string,
    body?: unknown,
    authzToken?: string,
    signal?: AbortSignal,
  ): Promise<T> {
    const token = await this.getToken();
    const headers: Record<string, string> = {
      'Content-Type': 'application/json',
      'X-App-Key': this.appKey,
      Authorization: `Bearer ${token}`,
    };
    if (authzToken) {
      headers['X-App-Authz'] = authzToken;
    }

    const res = await fetch(`${this.baseUrl}${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal,
    });

    if (!res.ok) {
      const text = await res.text().catch(() => '');
      throw new Error(`HTTP ${res.status}: ${text || res.statusText}`);
    }
    if (res.status === 204) {
      return undefined as T;
    }
    return (await res.json()) as T;
  }

  private async resolveAuthz(req: AuthzTokenRequest): Promise<string | undefined> {
    if (!this.getAuthzToken) return undefined;
    return await this.getAuthzToken(req);
  }

  private rejectAllPendingAcks(err: Error): void {
    this.pendingAcks.forEach((p) => {
      clearTimeout(p.timer);
      p.reject(err);
    });
    this.pendingAcks.clear();
  }

  private attachBrowserListeners(): void {
    if (typeof window !== 'undefined') {
      window.addEventListener('online', this.boundOnlineHandler);
      document.addEventListener('visibilitychange', this.boundVisibilityHandler);
    }
  }

  private detachBrowserListeners(): void {
    if (typeof window !== 'undefined') {
      window.removeEventListener('online', this.boundOnlineHandler);
      document.removeEventListener('visibilitychange', this.boundVisibilityHandler);
    }
  }

  private loadOrCreateDeviceId(): string {
    const storageKey = 'mgl_messaging_device_id';
    try {
      const existing = localStorage.getItem(storageKey);
      if (existing) return existing;
      const created = this.generateUUID();
      localStorage.setItem(storageKey, created);
      return created;
    } catch {
      return this.generateUUID();
    }
  }

  private generateUUID(): string {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID();
    }
    return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
      const r = (Math.random() * 16) | 0;
      const v = c === 'x' ? r : (r & 0x3) | 0x8;
      return v.toString(16);
    });
  }
}
