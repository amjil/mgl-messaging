-- Message full-text search via pg_trgm.
-- Index only non-deleted rows with non-empty normalized search_text.

CREATE EXTENSION IF NOT EXISTS pg_trgm;

ALTER TABLE messages
    ADD COLUMN IF NOT EXISTS search_text TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_messages_search_text_trgm
    ON messages USING GIN (search_text gin_trgm_ops)
    WHERE deleted_at IS NULL AND search_text <> '';

-- Accelerate single-conversation filtered search + keyset pagination.
CREATE INDEX IF NOT EXISTS idx_messages_conv_created_active
    ON messages (conversation_id, created_at DESC, message_id DESC)
    WHERE deleted_at IS NULL;
