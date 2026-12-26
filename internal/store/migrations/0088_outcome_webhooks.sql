CREATE TABLE webhook_endpoints (
    id              text PRIMARY KEY,
    workspace_id    text NOT NULL REFERENCES workspaces(id),
    name            text NOT NULL,
    description     text NOT NULL,
    url             text NOT NULL,
    signing_secret  bytea NOT NULL,
    key_id          text NOT NULL,
    state           text NOT NULL DEFAULT 'enabled' CHECK (state IN ('enabled','disabled')),
    disabled_reason text NOT NULL DEFAULT '',
    failing_since   timestamptz,
    lease_until     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT statement_timestamp(),
    updated_at      timestamptz NOT NULL DEFAULT statement_timestamp()
);
CREATE INDEX webhook_workspace ON webhook_endpoints (workspace_id, id);

-- Persist just the public notification inputs. Session deletion need not wait
-- for an external receiver, and no transcript or grade goes to that receiver.
CREATE TABLE webhook_deliveries (
    endpoint_id text NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    event_id    text NOT NULL,
    session_id  text NOT NULL,
    created_at  timestamptz NOT NULL,
    attempts    integer NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 3),
    ready_at    timestamptz NOT NULL DEFAULT statement_timestamp(),
    PRIMARY KEY (endpoint_id, event_id)
);
CREATE INDEX webhook_ready ON webhook_deliveries (ready_at, endpoint_id, event_id);

-- The insert covers both the grader and interruptions, including producers
-- still on the previous binary. Snapshot subscriptions inside the event write.
CREATE FUNCTION queue_outcome_webhook() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    notification_id text := 'whe_' || replace(gen_random_uuid()::text, '-', '');
BEGIN
    INSERT INTO webhook_deliveries(endpoint_id, event_id, session_id, created_at)
        SELECT e.id, notification_id, NEW.session_id, NEW.created_at
          FROM webhook_endpoints e JOIN workspaces w ON w.id = e.workspace_id
         WHERE e.workspace_id = NEW.workspace_id AND e.state = 'enabled' AND w.archived_at IS NULL
         ORDER BY e.id FOR SHARE OF e;
    RETURN NEW;
END $$;
CREATE TRIGGER queue_outcome_webhook AFTER INSERT ON events
    FOR EACH ROW WHEN (NEW.type = 'span.outcome_evaluation_end')
    EXECUTE FUNCTION queue_outcome_webhook();

-- Both manual and automatic pauses discard retries. A stale completion cannot
-- act on an endpoint after it is re-enabled.
CREATE FUNCTION cancel_webhook_deliveries() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM webhook_deliveries WHERE endpoint_id = NEW.id;
    RETURN NEW;
END $$;
CREATE TRIGGER cancel_webhook_deliveries AFTER UPDATE OF state ON webhook_endpoints
    FOR EACH ROW WHEN (NEW.state = 'disabled')
    EXECUTE FUNCTION cancel_webhook_deliveries();

-- Retire subscriptions in the workspace transaction. The state trigger
-- also drops any notifications queued earlier in that same transaction.
CREATE FUNCTION retire_workspace_webhooks() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE webhook_endpoints SET state = 'disabled', disabled_reason = 'workspace archived',
           lease_until = NULL, updated_at = NEW.archived_at
     WHERE workspace_id = NEW.id AND state = 'enabled';
    RETURN NULL;
END $$;
CREATE TRIGGER retire_workspace_webhooks AFTER UPDATE OF archived_at ON workspaces
    FOR EACH ROW WHEN (OLD.archived_at IS NULL AND NEW.archived_at IS NOT NULL)
    EXECUTE FUNCTION retire_workspace_webhooks();
