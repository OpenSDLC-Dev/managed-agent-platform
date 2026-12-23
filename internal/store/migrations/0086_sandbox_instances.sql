SET LOCAL lock_timeout = '2s';
CREATE TABLE session_sandbox_instances (
    workspace_id text NOT NULL,
    session_id text NOT NULL,
    instance_id text CHECK (instance_id <> ''),
    output_state text NOT NULL DEFAULT 'current'
        CHECK (output_state IN ('current', 'needs_tool', 'needs_harvest')),
    reset_pending boolean NOT NULL DEFAULT false,
    PRIMARY KEY (workspace_id, session_id),
    FOREIGN KEY (workspace_id, session_id) REFERENCES sessions(workspace_id, id) ON DELETE CASCADE
);
SET LOCAL lock_timeout TO DEFAULT;

-- At upgrade, NULL marks a Cloud workspace that must be identified before a
-- provision can create anything. A proposed or denied call alone is not
-- evidence of a workspace. A dispatched write can outlive its result.
WITH operated AS (
    SELECT workspace_id, session_id
      FROM events
     WHERE type = 'agent.tool_use' AND tool_dispatched
       AND payload->>'name' IN ('bash','write','edit')
    UNION
    SELECT u.workspace_id, u.session_id
      FROM events r
      JOIN events u ON u.id = r.payload->>'tool_use_id'
                   AND u.workspace_id = r.workspace_id AND u.session_id = r.session_id
     WHERE r.type = 'agent.tool_result' AND r.payload->>'is_error' IS DISTINCT FROM 'true'
       AND u.type = 'agent.tool_use'
       AND u.payload->>'name' IN ('bash','write','edit','read','glob','grep')
)
INSERT INTO session_sandbox_instances(workspace_id, session_id)
SELECT s.workspace_id, s.id
  FROM sessions s
  JOIN environments e ON e.workspace_id=s.workspace_id AND e.id=s.environment_id
  LEFT JOIN operated o ON o.workspace_id=s.workspace_id AND o.session_id=s.id
 WHERE e.kind='cloud'
   AND (o.session_id IS NOT NULL OR EXISTS (
       SELECT 1 FROM session_checkpoints c WHERE c.session_id=s.id
   ));
