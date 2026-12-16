-- Replace legacy outbox_events schema with standard mgl-event-bus tables.
-- Before applying: confirm no pending outbox backlog, or back up the old table.
DROP TABLE IF EXISTS outbox_events;

CREATE TABLE IF NOT EXISTS consumed_events (
    event_id      VARCHAR(64)  NOT NULL,
    consumer_name VARCHAR(128) NOT NULL,
    consumed_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    PRIMARY KEY (event_id, consumer_name)
);

CREATE INDEX IF NOT EXISTS idx_consumed_events_consumed_at
    ON consumed_events (consumed_at);

CREATE TABLE IF NOT EXISTS outbox_events (
    id              VARCHAR(64)  PRIMARY KEY,
    subject         VARCHAR(255) NOT NULL,
    payload         JSONB        NOT NULL,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    published_at    TIMESTAMPTZ,
    attempts        INTEGER      NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    last_error      TEXT
);

CREATE INDEX IF NOT EXISTS idx_outbox_events_pending
    ON outbox_events (next_attempt_at ASC, created_at ASC)
    WHERE published_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_outbox_events_published_at
    ON outbox_events (published_at)
    WHERE published_at IS NOT NULL;
