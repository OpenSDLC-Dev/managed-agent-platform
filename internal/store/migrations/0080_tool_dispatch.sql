-- An effect may have begun. An answer in the log supersedes this bit.
ALTER TABLE events ADD COLUMN tool_dispatched boolean NOT NULL DEFAULT false;

-- Only a user message addressed to this thread can clear this pause.
ALTER TABLE session_threads ADD COLUMN awaiting_tool_message boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT awaiting_tool_message_is_idle
        CHECK (NOT awaiting_tool_message OR status IN ('idle', 'terminated'));

-- A listing started before a work-cycle reset must not repopulate
-- the catalog or publish an error after the thread resumes.
ALTER TABLE session_threads ADD COLUMN mcp_discovery_generation bigint NOT NULL DEFAULT 0;

-- Until the sandbox acknowledges its new baseline, a later claimant
-- must distinguish a partially applied pull from a fresh local edit.
CREATE TABLE session_memory_refreshes (
    session_id text NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    memory_store_id text NOT NULL REFERENCES memory_stores(id) ON DELETE CASCADE,
    workspace_id text NOT NULL,
    revision uuid NOT NULL DEFAULT gen_random_uuid(),
    paths jsonb NOT NULL,
    PRIMARY KEY (session_id, memory_store_id)
);
CREATE INDEX session_memory_refreshes_store_idx ON session_memory_refreshes(memory_store_id);
