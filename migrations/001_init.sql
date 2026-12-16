-- Core schema for mgl-messaging v1.0

CREATE TABLE IF NOT EXISTS applications (
    app_id     UUID PRIMARY KEY,
    app_key    VARCHAR(64) NOT NULL UNIQUE,
    app_name   VARCHAR(128) NOT NULL,
    status     VARCHAR(20) NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Seed default Amjil ecosystem apps
INSERT INTO applications (app_id, app_key, app_name, status) VALUES
    ('11111111-1111-1111-1111-111111111111', 'xamt',    'Xamt',    'active'),
    ('22222222-2222-2222-2222-222222222222', 'zangila', 'Zangila', 'active'),
    ('33333333-3333-3333-3333-333333333333', 'nomio',   'Nomio',   'active')
ON CONFLICT (app_key) DO NOTHING;

CREATE TABLE IF NOT EXISTS conversations (
    conversation_id   UUID PRIMARY KEY,
    app_scope         VARCHAR(64) NOT NULL,
    conversation_type VARCHAR(20) NOT NULL,
    title             VARCHAR(255),
    avatar_file_id    UUID,
    sharing_policy    VARCHAR(20) NOT NULL DEFAULT 'private',
    last_sequence     BIGINT NOT NULL DEFAULT 0,
    created_by        UUID NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    archived_at       TIMESTAMPTZ,

    CHECK (conversation_type IN ('direct', 'group', 'channel')),
    CHECK (sharing_policy IN ('private', 'shared'))
);

CREATE TABLE IF NOT EXISTS conversation_members (
    conversation_id         UUID NOT NULL REFERENCES conversations(conversation_id),
    user_id                 UUID NOT NULL,
    member_role             VARCHAR(20) NOT NULL DEFAULT 'member',
    joined_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    left_at                 TIMESTAMPTZ,
    last_read_sequence      BIGINT NOT NULL DEFAULT 0,
    last_delivered_sequence BIGINT NOT NULL DEFAULT 0,
    muted_until             TIMESTAMPTZ,

    PRIMARY KEY (conversation_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_conv_members_user_active
    ON conversation_members (user_id)
    WHERE left_at IS NULL;

-- Guarantee at most one active owner per conversation at the DB layer.
CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_single_active_owner
    ON conversation_members (conversation_id)
    WHERE member_role = 'owner' AND left_at IS NULL;

CREATE TABLE IF NOT EXISTS direct_conversation_keys (
    scope_key       VARCHAR(128) NOT NULL,
    user_low        UUID NOT NULL,
    user_high       UUID NOT NULL,
    conversation_id UUID NOT NULL UNIQUE REFERENCES conversations(conversation_id),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    PRIMARY KEY (scope_key, user_low, user_high),
    CHECK (user_low < user_high)
);

CREATE TABLE IF NOT EXISTS messages (
    message_id        UUID PRIMARY KEY,
    conversation_id   UUID NOT NULL REFERENCES conversations(conversation_id),
    sequence          BIGINT NOT NULL,
    sender_id         UUID NOT NULL,
    client_message_id VARCHAR(128) NOT NULL,
    message_type      VARCHAR(32) NOT NULL,
    content           JSONB NOT NULL DEFAULT '{}',
    reply_to          UUID REFERENCES messages(message_id),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    edited_at         TIMESTAMPTZ,
    deleted_at        TIMESTAMPTZ,

    UNIQUE (conversation_id, sequence),
    UNIQUE (sender_id, client_message_id)
);

CREATE INDEX IF NOT EXISTS idx_messages_conv_seq
    ON messages (conversation_id, sequence DESC);

CREATE TABLE IF NOT EXISTS message_attachments (
    attachment_id   UUID PRIMARY KEY,
    message_id      UUID NOT NULL REFERENCES messages(message_id),
    storage_file_id UUID NOT NULL,
    attachment_type VARCHAR(32) NOT NULL,
    metadata        JSONB NOT NULL DEFAULT '{}',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_attachments_msg
    ON message_attachments (message_id);

CREATE TABLE IF NOT EXISTS message_receipts (
    message_id   UUID NOT NULL REFERENCES messages(message_id),
    user_id      UUID NOT NULL,
    delivered_at TIMESTAMPTZ,
    read_at      TIMESTAMPTZ,

    PRIMARY KEY (message_id, user_id)
);

CREATE TABLE IF NOT EXISTS user_presence (
    user_id      UUID PRIMARY KEY,
    status       VARCHAR(20) NOT NULL DEFAULT 'offline',
    last_seen_at TIMESTAMPTZ,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS outbox_events (
    event_id       UUID PRIMARY KEY,
    event_type     VARCHAR(128) NOT NULL,
    aggregate_type VARCHAR(64) NOT NULL,
    aggregate_id   UUID NOT NULL,
    payload        JSONB NOT NULL,
    status         VARCHAR(20) NOT NULL DEFAULT 'pending',
    retry_count    INTEGER NOT NULL DEFAULT 0,
    next_retry_at  TIMESTAMPTZ,
    last_error     TEXT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    published_at   TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_outbox_pending
    ON outbox_events (next_retry_at NULLS FIRST, created_at ASC)
    WHERE status = 'pending';
