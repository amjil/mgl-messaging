import { onUnmounted, reactive, ref } from 'vue';
import { MessagingClient } from './client';
import { OfflineOutbox } from './outbox';
import type {
  Attachment,
  ConnectionState,
  Conversation,
  Message,
  MessagingClientOptions,
  PendingMessage,
  UIMessage,
} from './types';

const MAX_AUTO_RETRIES = 5;

export function useMessaging(options: MessagingClientOptions) {
  const client = new MessagingClient(options);
  const outbox = new OfflineOutbox();

  const connectionState = ref<ConnectionState>('disconnected');
  const currentUserId = ref<string>(options.currentUserId ?? '');
  const conversations = ref<Conversation[]>([]);
  const messagesByConv = reactive<Record<string, UIMessage[]>>({});

  // Confirmed server messages: convId -> Map<message_id, Message>
  const confirmedIndex = new Map<string, Map<string, Message>>();
  // Pending/failed local messages: client_message_id -> PendingMessage
  const pendingIndex = new Map<string, PendingMessage>();
  // Highest confirmed sequence per conversation for after_sequence catch-up sync
  const maxSeqByConv = new Map<string, number>();

  let isFlushing = false;

  // ---------- View Merging & Reconciliation ----------

  function rebuildConversationList(convId: string): void {
    const confirmedMap = confirmedIndex.get(convId);
    const confirmed: UIMessage[] = confirmedMap
      ? Array.from(confirmedMap.values())
          .sort((a, b) => a.sequence - b.sequence)
          .map((m) => ({ ...m, delivery_status: 'sent' }))
      : [];

    const pending: UIMessage[] = [];
    pendingIndex.forEach((p) => {
      if (p.conversation_id !== convId) return;
      pending.push({
        // Temporary local key until server assigns message_id
        message_id: `local:${p.client_message_id}`,
        conversation_id: p.conversation_id,
        sequence: Number.MAX_SAFE_INTEGER,
        sender_id: p.sender_id,
        client_message_id: p.client_message_id,
        message_type: p.message_type,
        content: p.content,
        reply_to: p.reply_to,
        attachments: p.attachments,
        created_at: p.created_at,
        edited_at: null,
        deleted_at: null,
        delivery_status: p.status,
        error: p.error,
      });
    });
    pending.sort((a, b) => a.created_at.localeCompare(b.created_at));

    messagesByConv[convId] = [...confirmed, ...pending];
  }

  function upsertConfirmedMessages(convId: string, incoming: Message[]): void {
    if (incoming.length === 0) return;

    let bucket = confirmedIndex.get(convId);
    if (!bucket) {
      bucket = new Map<string, Message>();
      confirmedIndex.set(convId, bucket);
    }

    let maxSeq = maxSeqByConv.get(convId) ?? 0;
    for (const msg of incoming) {
      bucket.set(msg.message_id, msg);
      if (msg.sequence > maxSeq) {
        maxSeq = msg.sequence;
      }
      // Reconcile optimistic message automatically via client_message_id.
      if (msg.client_message_id && pendingIndex.has(msg.client_message_id)) {
        pendingIndex.delete(msg.client_message_id);
        void outbox.remove(msg.client_message_id);
      }
    }
    maxSeqByConv.set(convId, maxSeq);

    const conv = conversations.value.find((c) => c.conversation_id === convId);
    if (conv && maxSeq > conv.last_sequence) {
      conv.last_sequence = maxSeq;
    }
    rebuildConversationList(convId);
  }

  // ---------- Outbox Flush Engine ----------

  async function flushOutbox(): Promise<void> {
    if (isFlushing) return;
    if (typeof navigator !== 'undefined' && !navigator.onLine) return;

    isFlushing = true;
    try {
      const queued = Array.from(pendingIndex.values())
        .filter((item) => item.status === 'queued')
        .sort((a, b) => a.created_at.localeCompare(b.created_at));

      for (const item of queued) {
        // Re-check in case message.new already reconciled it while flushing earlier items.
        if (!pendingIndex.has(item.client_message_id)) continue;
        await deliverPendingItem(item);
      }
    } finally {
      isFlushing = false;
    }
  }

  async function deliverPendingItem(item: PendingMessage): Promise<void> {
    item.status = 'sending';
    item.error = undefined;
    await outbox.put(item);
    rebuildConversationList(item.conversation_id);

    try {
      const ack = await client.sendMessage({
        conversation_id: item.conversation_id,
        client_message_id: item.client_message_id,
        message_type: item.message_type,
        content: item.content,
        reply_to: item.reply_to,
        attachments: item.attachments,
      });

      // Remove from local outbox and promote to confirmed if message.new has not arrived yet.
      pendingIndex.delete(item.client_message_id);
      await outbox.remove(item.client_message_id);

      const alreadyConfirmed = confirmedIndex.get(item.conversation_id)?.has(ack.message_id);
      if (!alreadyConfirmed) {
        upsertConfirmedMessages(item.conversation_id, [
          {
            message_id: ack.message_id,
            conversation_id: ack.conversation_id,
            sequence: ack.sequence,
            sender_id: item.sender_id,
            client_message_id: item.client_message_id,
            message_type: item.message_type,
            content: item.content,
            reply_to: item.reply_to,
            attachments: item.attachments,
            created_at: item.created_at,
            edited_at: null,
            deleted_at: null,
          },
        ]);
      } else {
        rebuildConversationList(item.conversation_id);
      }
    } catch (err) {
      const errMsg = err instanceof Error ? err.message : 'send failed';
      item.retry_count += 1;

      const isPermanentClientErr = /^HTTP 4\d\d/.test(errMsg) && !errMsg.startsWith('HTTP 408') && !errMsg.startsWith('HTTP 429');
      const isOffline = typeof navigator !== 'undefined' && !navigator.onLine;

      if (isPermanentClientErr || (!isOffline && item.retry_count >= MAX_AUTO_RETRIES)) {
        item.status = 'failed';
        item.error = errMsg;
      } else {
        // Keep queued for automatic retry once connectivity or WS recovers.
        item.status = 'queued';
        item.error = errMsg;
      }
      await outbox.put(item);
      rebuildConversationList(item.conversation_id);
    }
  }

  // ---------- Client & Network Event Bindings ----------

  async function syncAllLoadedConversations(): Promise<void> {
    const entries = Array.from(maxSeqByConv.entries());
    await Promise.allSettled(
      entries.map(async ([convId, lastSeq]) => {
        if (lastSeq <= 0) return;
        const missed = await client.syncMissedMessages(convId, lastSeq);
        upsertConfirmedMessages(convId, missed);
      }),
    );
  }

  const offState = client.on('stateChange', (s) => {
    connectionState.value = s;
  });

  const offReady = client.on('ready', ({ user_id, isReconnect }) => {
    currentUserId.value = user_id;
    if (isReconnect) {
      void syncAllLoadedConversations();
    }
    // Flush queued offline messages as soon as the socket is ready.
    void flushOutbox();
  });

  const offNew = client.on('messageNew', (msg) => {
    upsertConfirmedMessages(msg.conversation_id, [msg]);
  });

  const offUpdated = client.on('messageUpdated', (msg) => {
    upsertConfirmedMessages(msg.conversation_id, [msg]);
  });

  const offDeleted = client.on('messageDeleted', ({ message_id, conversation_id, deleted_at }) => {
    const existing = confirmedIndex.get(conversation_id)?.get(message_id);
    if (!existing) return;
    upsertConfirmedMessages(conversation_id, [
      { ...existing, content: {}, attachments: [], deleted_at },
    ]);
  });

  const onBrowserOnline = () => {
    void flushOutbox();
  };
  if (typeof window !== 'undefined') {
    window.addEventListener('online', onBrowserOnline);
  }

  // ---------- Public Actions ----------

  async function start(): Promise<void> {
    // 1. Hydrate persisted offline queue first so pending bubbles render immediately.
    const persisted = await outbox.resetStaleSending();
    const touchedConvs = new Set<string>();
    for (const item of persisted) {
      pendingIndex.set(item.client_message_id, item);
      touchedConvs.add(item.conversation_id);
    }
    touchedConvs.forEach((cid) => rebuildConversationList(cid));

    // 2. Connect WS and load conversations (gracefully tolerating offline start).
    await client.connect();
    try {
      await refreshConversations();
    } catch {
      // Offline at boot; conversations will refresh once online.
    }
    void flushOutbox();
  }

  async function refreshConversations(): Promise<void> {
    const res = await client.listConversations({ limit: 50 });
    conversations.value = res.items;
  }

  async function openConversation(convId: string, limit = 50): Promise<void> {
    rebuildConversationList(convId);
    const existingMax = maxSeqByConv.get(convId);
    if (existingMax && existingMax > 0) {
      const missed = await client.syncMissedMessages(convId, existingMax);
      upsertConfirmedMessages(convId, missed);
    } else {
      const history = await client.listMessages(convId, { limit });
      upsertConfirmedMessages(convId, history);
    }

    const latestSeq = maxSeqByConv.get(convId) ?? 0;
    if (latestSeq > 0) {
      void client.markRead(convId, latestSeq);
    }
  }

  async function loadOlderMessages(convId: string, limit = 50): Promise<boolean> {
    const confirmedMap = confirmedIndex.get(convId);
    if (!confirmedMap || confirmedMap.size === 0) {
      await openConversation(convId, limit);
      return (confirmedIndex.get(convId)?.size ?? 0) >= limit;
    }

    let oldestSeq = Number.MAX_SAFE_INTEGER;
    confirmedMap.forEach((m) => {
      if (m.sequence < oldestSeq) oldestSeq = m.sequence;
    });
    if (oldestSeq <= 1 || oldestSeq === Number.MAX_SAFE_INTEGER) return false;

    const older = await client.listMessages(convId, {
      before_sequence: oldestSeq,
      limit,
    });
    upsertConfirmedMessages(convId, older);
    return older.length >= limit;
  }

  /**
   * Optimistically enqueues a message into IndexedDB & UI, then attempts immediate delivery.
   */
  async function sendOptimistic(
    convId: string,
    messageType: string,
    content: Record<string, unknown>,
    opts?: { replyTo?: string | null; attachments?: Attachment[] },
  ): Promise<string> {
    const clientMsgId = generateClientId();
    const pending: PendingMessage = {
      client_message_id: clientMsgId,
      conversation_id: convId,
      sender_id: currentUserId.value,
      message_type: messageType,
      content,
      reply_to: opts?.replyTo ?? null,
      attachments: opts?.attachments ?? [],
      created_at: new Date().toISOString(),
      status: 'queued',
      retry_count: 0,
    };

    pendingIndex.set(clientMsgId, pending);
    await outbox.put(pending);
    rebuildConversationList(convId);

    // Fire-and-forget flush; UI reacts to status transitions automatically.
    void flushOutbox();
    return clientMsgId;
  }

  async function sendText(convId: string, text: string, replyTo?: string | null): Promise<string> {
    return sendOptimistic(convId, 'text', { text }, { replyTo });
  }

  /** Manual retry for a failed message (reuses identical client_message_id for idempotency). */
  async function retryMessage(clientMessageId: string): Promise<void> {
    const item = pendingIndex.get(clientMessageId);
    if (!item) return;
    item.status = 'queued';
    item.retry_count = 0;
    item.error = undefined;
    await outbox.put(item);
    rebuildConversationList(item.conversation_id);
    await flushOutbox();
  }

  /** Discards a failed or queued local message before it reaches the server. */
  async function removePendingMessage(clientMessageId: string): Promise<void> {
    const item = pendingIndex.get(clientMessageId);
    if (!item) return;
    pendingIndex.delete(clientMessageId);
    await outbox.remove(clientMessageId);
    rebuildConversationList(item.conversation_id);
  }

  function destroy(): void {
    offState();
    offReady();
    offNew();
    offUpdated();
    offDeleted();
    if (typeof window !== 'undefined') {
      window.removeEventListener('online', onBrowserOnline);
    }
    client.disconnect();
  }

  onUnmounted(destroy);

  return {
    client,
    connectionState,
    conversations,
    messagesByConv,
    start,
    destroy,
    refreshConversations,
    openConversation,
    loadOlderMessages,
    sendOptimistic,
    sendText,
    retryMessage,
    removePendingMessage,
    flushOutbox,
  };
}

function generateClientId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
    const r = (Math.random() * 16) | 0;
    const v = c === 'x' ? r : (r & 0x3) | 0x8;
    return v.toString(16);
  });
}
