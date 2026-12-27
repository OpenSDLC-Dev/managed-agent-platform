-- Cross-agent cursors filter by time in version order. The trailing
-- key lets the index reject snapshots before fetching their specs.
-- A sparse page can still walk the agent's entire index range.
SET LOCAL lock_timeout = '2s';
CREATE INDEX agent_versions_cursor_idx ON agent_versions (agent_id, version, created_at);
