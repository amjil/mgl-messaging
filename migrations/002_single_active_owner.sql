-- Guarantee at most one active owner per conversation at the DB layer.
-- Safe to run on existing deployments that already applied 001_init.sql.
CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_single_active_owner
    ON conversation_members (conversation_id)
    WHERE member_role = 'owner' AND left_at IS NULL;
