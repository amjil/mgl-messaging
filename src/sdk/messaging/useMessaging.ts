import { onUnmounted, reactive, ref } from 'vue';
import { MessagingClient } from './client';
import { OfflineOutbox } from './outbox';
import type {
  Attachment,
  ConnectionState,
  Conversation,
  ConversationMember,
  LastMessagePreview,
  MemberAddedEvent,
  MemberRemovedEvent,
  MemberRole,
  MemberRoleUpdatedEvent,
  Message,
  MessagingClientOptions,
  PendingMessage,
  UIMessage,
} from './types';

const MAX_AUTO_RETRIES = 5;

const ROLE_WEIGHT: Record<MemberRole, number> = {
  owner: 0,
  admin: 1,
  member: 2,
};

function sortMembers(list: ConversationMember[]): ConversationMember[] {
  return [...list].sort((a, b) => {
    const diff = (ROLE_WEIGHT[a.member_role] ?? 2) - (ROLE_WEIGHT[b.member_role] ?? 2);
    if (diff !== 0) return diff;
    return a.joined_at.localeCompare(b.joined_at);
  });
}

function buildLastMessagePreview(msg: Message): LastMessagePreview {
  const base: LastMessagePreview = {
    message_id: msg.message_id,
    sequence: msg.sequence,
    sender_id: msg.sender_id,
    message_type: msg.message_type,
    deleted_at: msg.deleted_at,
    created_at: msg.created_at,
  };
  if (msg.deleted_at) return base;

  const content = (msg.content ?? {}) as Record<string, unknown>;
  const voiceObj = content.voice as { duration_ms?: unknown } | undefined;
  const hasVoiceAtt = (msg.attachments ?? []).some(
    (a) => a.metadata?.kind === 'voice' || a.attachment_type === 'audio' || a.attachment_type === 'voice',
  );
  if (voiceObj || hasVoiceAtt) {
    const dur = Number(voiceObj?.duration_ms ?? msg.attachments?.[0]?.metadata?.duration_ms ?? 0);
    return {
      ...base,
      is_voice: true,
      ...(Number.isFinite(dur) && dur > 0 ? { voice_duration_ms: Math.round(dur) } : {}),
    };
  }

  if (msg.message_type === 'shared_post' || content.type === 'shared_post') {
    const raw = String(content.excerpt || content.author_name || '').trim();
    return {
      ...base,
      message_type: 'shared_post',
      preview: raw ? Array.from(raw).slice(0, 80).join('') : '',
    };
  }

  const rawText = String(content.text || content.title || '').replace(/[\r\n\t]+/g, ' ').trim();
  if (rawText) {
    base.preview = Array.from(rawText).slice(0, 80).join('');
  }
  return base;
}

export function useMessaging(options: MessagingClientOptions) {
  const client = new MessagingClient(options);
  const outbox = new OfflineOutbox();

  const connectionState = ref<ConnectionState>('disconnected');
  const currentUserId = ref<string>(options.currentUserId ?? '');
  const conversations = ref<Conversation[]>([]);
  const messagesByConv = reactive<Record<string, UIMessage[]>>({});
  const membersByConv = reactive<Record<string, ConversationMember[]>>({});

  interface JumpViewState {
    anchorMessageId: string;
    anchorSeq: number;
    items: UIMessage[];
    hasOlder: boolean;
    hasNewer: boolean;
  }

  const jumpViewByConv = reactive<Record<string, JumpViewState | undefined>>({});

  // Confirmed server messages: convId -> Map<message_id, Message>
  const confirmedIndex = new Map<string, Map<string, Message>>();
  // Pending/failed local messages: client_message_id -> PendingMessage
  const pendingIndex = new Map<string, PendingMessage>();
  // Highest confirmed sequence per conversation for after_sequence catch-up sync
  const maxSeqByConv = new Map<string, number>();

  let isFlushing = false;

  // ---------- Member State Helpers (Idempotent) ----------

  function applyMemberAdded(evt: MemberAddedEvent): void {
    const convId = evt.conversation_id;

    // If current user was added to a conversation not in the local list, refresh conversations.
    if (
      currentUserId.value &&
      evt.user_ids.includes(currentUserId.value) &&
      !conversations.value.some((c) => c.conversation_id === convId)
    ) {
      void refreshConversations();
    }

    // Only patch member list in memory if this conversation's members were already loaded.
    const existing = membersByConv[convId];
    if (!existing) return;

    const byUser = new Map(existing.map((m) => [m.user_id, m]));
    let changed = false;
    for (const uid of evt.user_ids) {
      if (!byUser.has(uid)) {
        byUser.set(uid, {
          conversation_id: convId,
          user_id: uid,
          member_role: 'member',
          joined_at: evt.occurred_at,
          last_read_sequence: 0,
          last_delivered_sequence: 0,
        });
        changed = true;
      }
    }
    if (changed) {
      membersByConv[convId] = sortMembers(Array.from(byUser.values()));
    }
  }

  function applyMemberRemoved(evt: MemberRemovedEvent): void {
    const convId = evt.conversation_id;

    // Remove conversation locally when current user leaves or is kicked.
    if (currentUserId.value && evt.user_id === currentUserId.value) {
      conversations.value = conversations.value.filter((c) => c.conversation_id !== convId);
      delete membersByConv[convId];
      maxSeqByConv.delete(convId);
      return;
    }

    const existing = membersByConv[convId];
    if (!existing) return;
    membersByConv[convId] = existing.filter((m) => m.user_id !== evt.user_id);
  }

  function applyMemberRoleUpdated(evt: MemberRoleUpdatedEvent): void {
    const existing = membersByConv[evt.conversation_id];
    if (!existing) return;

    let changed = false;
    const updated = existing.map((m) => {
      if (m.user_id === evt.user_id && m.member_role !== evt.new_role) {
        changed = true;
        return { ...m, member_role: evt.new_role };
      }
      if (
        evt.previous_owner_id &&
        evt.previous_owner_role &&
        m.user_id === evt.previous_owner_id &&
        m.member_role !== evt.previous_owner_role
      ) {
        changed = true;
        return { ...m, member_role: evt.previous_owner_role };
      }
      return m;
    });

    if (changed) {
      membersByConv[evt.conversation_id] = sortMembers(updated);
    }
  }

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
      if (msg.client_message_id && pendingIndex.has(msg.client_message_id)) {
        pendingIndex.delete(msg.client_message_id);
        void outbox.remove(msg.client_message_id);
      }
    }
    maxSeqByConv.set(convId, maxSeq);

    const conv = conversations.value.find((c) => c.conversation_id === convId);
    if (conv) {
      if (maxSeq > conv.last_sequence) {
        conv.last_sequence = maxSeq;
      }
      let latestMsg: Message | undefined;
      bucket.forEach((m) => {
        if (!latestMsg || m.sequence > latestMsg.sequence) {
          latestMsg = m;
        }
      });
      if (latestMsg && latestMsg.sequence >= (conv.last_message?.sequence ?? 0)) {
        conv.last_message = buildLastMessagePreview(latestMsg);
        if (latestMsg.created_at > conv.updated_at) {
          conv.updated_at = latestMsg.created_at;
        }
      }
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

      pendingIndex.delete(item.client_message_id);
      await outbox.remove(item.client_message_id);

      const alreadyConfirmed = confirmedIndex.get(item.conversation_id)?.has(ack.message_id);
      if (!alreadyConfirmed) {
        upsertConfirmedMessages(item.conversation_id, [
          {
            message_id: ack.message_id,
            conversation_id: ack.conversation_id,
            sequence: ack.sequence,
            sender_id: item.sender_id || currentUserId.value,
            client_message_id: item.client_message_id,
            message_type: item.message_type,
            content: item.content,
            reply_to: item.reply_to,
            attachments: ack.attachments?.length ? ack.attachments : item.attachments,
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

      const isPermanentErr =
        Boolean((err as { permanent?: boolean } | null)?.permanent) ||
        (/^HTTP 4\d\d/.test(errMsg) && !errMsg.startsWith('HTTP 408') && !errMsg.startsWith('HTTP 429'));
      const isOffline = typeof navigator !== 'undefined' && !navigator.onLine;

      if (isPermanentErr || (!isOffline && item.retry_count >= MAX_AUTO_RETRIES)) {
        item.status = 'failed';
        item.error = errMsg;
      } else {
        item.status = 'queued';
        item.error = errMsg;
      }
      await outbox.put(item);
      rebuildConversationList(item.conversation_id);
    }
  }

  // ---------- Client & Network Event Bindings ----------

  async function syncAllLoadedConversations(): Promise<void> {
    const seqEntries = Array.from(maxSeqByConv.entries());
    const loadedMemberConvIds = Object.keys(membersByConv);

    await Promise.allSettled([
      ...seqEntries.map(async ([convId, lastSeq]) => {
        if (lastSeq <= 0) return;
        const missed = await client.syncMissedMessages(convId, lastSeq);
        upsertConfirmedMessages(convId, missed);
      }),
      // Refresh loaded member lists in case membership or roles changed while offline.
      ...loadedMemberConvIds.map(async (convId) => {
        await loadMembers(convId);
      }),
    ]);
  }

  const offState = client.on('stateChange', (s) => {
    connectionState.value = s;
  });

  const offReady = client.on('ready', ({ user_id, isReconnect }) => {
    currentUserId.value = user_id;

    // Backfill sender_id for messages queued offline before initial auth ready.
    const touchedConvs = new Set<string>();
    pendingIndex.forEach((item) => {
      if (!item.sender_id) {
        item.sender_id = user_id;
        void outbox.put(item);
        touchedConvs.add(item.conversation_id);
      }
    });
    touchedConvs.forEach((cid) => rebuildConversationList(cid));

    if (isReconnect) {
      void syncAllLoadedConversations();
    }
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

  const offMemberAdded = client.on('memberAdded', applyMemberAdded);
  const offMemberRemoved = client.on('memberRemoved', applyMemberRemoved);
  const offMemberRoleUpdated = client.on('memberRoleUpdated', applyMemberRoleUpdated);

  const onBrowserOnline = () => {
    void flushOutbox();
  };
  if (typeof window !== 'undefined') {
    window.addEventListener('online', onBrowserOnline);
  }

  // ---------- Public Actions ----------

  async function start(): Promise<void> {
    const persisted = await outbox.resetStaleSending();
    const touchedConvs = new Set<string>();
    for (const item of persisted) {
      pendingIndex.set(item.client_message_id, item);
      touchedConvs.add(item.conversation_id);
    }
    touchedConvs.forEach((cid) => rebuildConversationList(cid));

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

  async function jumpToMessage(convId: string, messageId: string, limit = 40): Promise<JumpViewState> {
    const res = await client.listMessagesAround(convId, messageId, limit);
    const state: JumpViewState = {
      anchorMessageId: res.anchor_message_id,
      anchorSeq: res.anchor_seq,
      items: res.items.map((m) => ({ ...m, delivery_status: 'sent' })),
      hasOlder: res.has_older,
      hasNewer: res.has_newer,
    };
    jumpViewByConv[convId] = state;
    return state;
  }

  async function loadJumpOlder(convId: string, limit = 40): Promise<boolean> {
    const view = jumpViewByConv[convId];
    if (!view || !view.hasOlder || view.items.length === 0) return false;
    const oldestSeq = view.items[0].sequence;
    const older = await client.listMessages(convId, { before_sequence: oldestSeq, limit });
    const ordered = [...older].sort((a, b) => a.sequence - b.sequence).map((m) => ({ ...m, delivery_status: 'sent' as const }));
    const seen = new Set(view.items.map((m) => m.message_id));
    const merged = [...ordered.filter((m) => !seen.has(m.message_id)), ...view.items];
    view.items = merged;
    view.hasOlder = older.length >= limit;
    return view.hasOlder;
  }

  async function loadJumpNewer(convId: string, limit = 40): Promise<boolean> {
    const view = jumpViewByConv[convId];
    if (!view || !view.hasNewer || view.items.length === 0) return false;
    const newestSeq = view.items[view.items.length - 1].sequence;
    const newer = await client.listMessages(convId, { after_sequence: newestSeq, limit });
    const ordered = [...newer].sort((a, b) => a.sequence - b.sequence).map((m) => ({ ...m, delivery_status: 'sent' as const }));
    const seen = new Set(view.items.map((m) => m.message_id));
    view.items = [...view.items, ...ordered.filter((m) => !seen.has(m.message_id))];
    view.hasNewer = newer.length >= limit;
    return view.hasNewer;
  }

  function exitJumpMode(convId: string): void {
    delete jumpViewByConv[convId];
  }

  // ---------- Member Management Actions ----------

  async function loadMembers(convId: string): Promise<ConversationMember[]> {
    const items = await client.listMembers(convId);
    const sorted = sortMembers(items);
    membersByConv[convId] = sorted;
    return sorted;
  }

  async function addMembers(convId: string, userIds: string[]): Promise<void> {
    if (userIds.length === 0) return;
    await client.addMembers(convId, userIds);
    applyMemberAdded({
      conversation_id: convId,
      user_ids: userIds,
      added_by: currentUserId.value,
      occurred_at: new Date().toISOString(),
    });
  }

  async function removeMember(convId: string, userId: string): Promise<void> {
    await client.removeMember(convId, userId);
    applyMemberRemoved({
      conversation_id: convId,
      user_id: userId,
      removed_by: currentUserId.value,
      reason: userId === currentUserId.value ? 'left' : 'removed',
      occurred_at: new Date().toISOString(),
    });
  }

  async function leaveConversation(convId: string): Promise<void> {
    if (!currentUserId.value) {
      throw new Error('currentUserId is not initialized yet');
    }
    await removeMember(convId, currentUserId.value);
  }

  async function updateMemberRole(convId: string, userId: string, role: MemberRole): Promise<void> {
    const prevRole = membersByConv[convId]?.find((m) => m.user_id === userId)?.member_role ?? 'member';
    await client.updateMemberRole(convId, userId, role);

    applyMemberRoleUpdated({
      conversation_id: convId,
      user_id: userId,
      old_role: prevRole,
      new_role: role,
      updated_by: currentUserId.value,
      occurred_at: new Date().toISOString(),
      ...(role === 'owner'
        ? { previous_owner_id: currentUserId.value, previous_owner_role: 'admin' as MemberRole }
        : {}),
    });
  }

  /** Helper for rendering owner/admin UI controls in group and channel panels. */
  function getMyRole(convId: string): MemberRole | null {
    if (!currentUserId.value) return null;
    return membersByConv[convId]?.find((m) => m.user_id === currentUserId.value)?.member_role ?? null;
  }

  // ---------- Message Sending Actions ----------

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

    void flushOutbox();
    return clientMsgId;
  }

  async function sendText(convId: string, text: string, replyTo?: string | null): Promise<string> {
    return sendOptimistic(convId, 'text', { text }, { replyTo });
  }

  async function editMessage(messageId: string, content: Record<string, unknown>): Promise<Message> {
    const updated = await client.editMessage(messageId, content);
    upsertConfirmedMessages(updated.conversation_id, [updated]);
    return updated;
  }

  async function recallMessage(convId: string, messageId: string): Promise<void> {
    await client.recallMessage(messageId);
    const existing = confirmedIndex.get(convId)?.get(messageId);
    if (existing) {
      upsertConfirmedMessages(convId, [
        { ...existing, content: {}, attachments: [], deleted_at: new Date().toISOString() },
      ]);
    }
  }

  async function markRead(convId: string, lastReadSequence: number): Promise<void> {
    await client.markRead(convId, lastReadSequence);
    const conv = conversations.value.find((c) => c.conversation_id === convId);
    if (conv && lastReadSequence > (conv.last_read_sequence ?? 0)) {
      conv.last_read_sequence = lastReadSequence;
    }
  }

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
    offMemberAdded();
    offMemberRemoved();
    offMemberRoleUpdated();
    if (typeof window !== 'undefined') {
      window.removeEventListener('online', onBrowserOnline);
    }
    client.disconnect();
  }

  onUnmounted(destroy);

  return {
    client,
    connectionState,
    currentUserId,
    conversations,
    messagesByConv,
    membersByConv,
    start,
    destroy,
    refreshConversations,
    openConversation,
    loadOlderMessages,
    jumpViewByConv,
    jumpToMessage,
    loadJumpOlder,
    loadJumpNewer,
    exitJumpMode,
    loadMembers,
    addMembers,
    removeMember,
    leaveConversation,
    updateMemberRole,
    getMyRole,
    sendOptimistic,
    sendText,
    editMessage,
    recallMessage,
    markRead,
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
