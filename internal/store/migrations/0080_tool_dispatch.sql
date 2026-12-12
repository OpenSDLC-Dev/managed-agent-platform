-- An effect may have begun. An answer in the log supersedes this bit.
ALTER TABLE events ADD COLUMN tool_dispatched boolean NOT NULL DEFAULT false;

-- Only a user message addressed to this thread can clear this pause.
ALTER TABLE session_threads ADD COLUMN awaiting_tool_message boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT awaiting_tool_message_is_idle
        CHECK (NOT awaiting_tool_message OR status IN ('idle', 'terminated'));

-- A listing started before a work-cycle reset must not repopulate
-- the catalog or publish an error after the thread resumes.
ALTER TABLE session_threads ADD COLUMN mcp_discovery_generation bigint NOT NULL DEFAULT 0;
