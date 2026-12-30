export type ConversationType = 'direct' | 'group' | 'channel';
export type SharingPolicy = 'private' | 'shared';
export type ConnectionState = 'disconnected' | 'connecting' | 'connected' | 'reconnecting';

export type DeliveryStatus = 'queued' | 'sending' | 'sent' | 'failed';

export interface Attachment {
  attachment_id?: string;
  storage_file_id: string;
  attachment_type: string;
  metadata?: Record<string, unknown>;
}

export interface AttachmentGrant {
  attachment_id: string;
  object_id: string;
  resource_type: 'file' | 'image';
  variant?: 'medium' | 'thumbnail';
  url: string;
  token: string;
  expires_at: string;
}

export interface LastMessagePreview {
  message_id: string;
  sequence: number;
  sender_id: string;
  message_type: string;
  preview?: string;
  is_voice?: boolean;
  voice_duration_ms?: number;
  deleted_at?: string | null;
  created_at: string;
}

export interface Conversation {
  conversation_id: string;
  app_scope: string;
  conversation_type: ConversationType;
  title?: string;
  avatar_file_id?: string;
  sharing_policy: SharingPolicy;
  last_sequence: number;
  created_by: string;
  created_at: string;
  updated_at: string;
  last_read_sequence?: number;
  last_delivered_sequence?: number;
  last_message?: LastMessagePreview | null;
}

export interface Message {
  message_id: string;
  conversation_id: string;
  sequence: number;
  sender_id: string;
  client_message_id?: string;
  message_type: string;
  content: Record<string, unknown>;
  reply_to: string | null;
  attachments: Attachment[];
  created_at: string;
  edited_at: string | null;
  deleted_at: string | null;
}

export interface PendingMessage {
  client_message_id: string;
  conversation_id: string;
  sender_id: string;
  message_type: string;
  content: Record<string, unknown>;
  reply_to: string | null;
  attachments: Attachment[];
  created_at: string;
  status: Exclude<DeliveryStatus, 'sent'>;
  retry_count: number;
  error?: string;
}

/** Unified message shape rendered by Vue components */
export interface UIMessage extends Message {
  delivery_status: DeliveryStatus;
  error?: string;
}

export type MemberRole = 'owner' | 'admin' | 'member';

export interface ConversationMember {
  conversation_id: string;
  user_id: string;
  member_role: MemberRole;
  joined_at: string;
  last_read_sequence: number;
  last_delivered_sequence: number;
  muted_until?: string | null;
}

export interface MemberAddedEvent {
  conversation_id: string;
  user_ids: string[];
  added_by: string;
  occurred_at: string;
}

export interface MemberRemovedEvent {
  conversation_id: string;
  user_id: string;
  removed_by: string;
  reason: 'left' | 'removed';
  occurred_at: string;
}

export interface MemberRoleUpdatedEvent {
  conversation_id: string;
  user_id: string;
  old_role: MemberRole;
  new_role: MemberRole;
  updated_by: string;
  occurred_at: string;
  previous_owner_id?: string;
  previous_owner_role?: MemberRole;
}

export interface Presence {
  user_id: string;
  status: 'online' | 'offline' | 'away';
  last_seen_at: string | null;
}

export interface MessageSearchHit {
  message_id: string;
  conversation_id: string;
  sequence: number;
  sender_id: string;
  message_type: string;
  snippet: string;
  created_at: string;
}

export interface MessageSearchResult {
  items: MessageSearchHit[];
  matched_tokens: string[];
  next_cursor?: string;
}

export interface MessageSearchParams {
  q: string;
  conversation_id?: string;
  conversation_ids?: string[];
  sender_id?: string;
  after?: string;
  before?: string;
  limit?: number;
  cursor?: string;
}

export interface MessageAroundResult {
  items: Message[];
  anchor_message_id: string;
  anchor_seq: number;
  has_older: boolean;
  has_newer: boolean;
}

export interface SendMessagePayload {
  conversation_id: string;
  client_message_id?: string;
  message_type: string;
  content: Record<string, unknown>;
  reply_to?: string | null;
  attachments?: Attachment[];
}

export interface WSTicketResponse {
  ticket: string;
  expires_at: string;
}

export interface WSFrame<T = unknown> {
  type: string;
  data: T;
}

export type AuthzAction =
  | 'direct.create'
  | 'channel.create'
  | 'message.read'
  | 'message.send';

export interface AuthzTokenRequest {
  action: AuthzAction;
  conversationId?: string;
  targetUserId?: string;
}

export interface MessagingClientOptions {
  /** Base HTTP URL, e.g. "https://messaging.amjil.net" */
  baseUrl: string;
  /** Registered Amjil app key: "xamt" | "zangila" | "nomio" */
  appKey: string;
  /** Returns the current Amjil ID access token (supports async refresh) */
  getToken: () => string | Promise<string>;
  /** Optional current user UUID for optimistic rendering before first WS ready frame */
  currentUserId?: string;
  /** Optional stable device ID; defaults to a persisted UUID in localStorage */
  deviceId?: string;
  /** Heartbeat ping interval in ms (default: 25000) */
  heartbeatIntervalMs?: number;
  /** Max wait time for server pong before treating socket as zombie in ms (default: 10000) */
  heartbeatTimeoutMs?: number;
  /** Max reconnect backoff delay in ms (default: 30000) */
  maxReconnectDelayMs?: number;
  /** Optional provider for short-lived business-app authz tokens (Xamt / Zangila) */
  getAuthzToken?: (req: AuthzTokenRequest) => string | undefined | Promise<string | undefined>;
}
