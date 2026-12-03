ALTER TABLE work_items DROP CONSTRAINT work_items_kind_check;
ALTER TABLE work_items ADD CONSTRAINT work_items_kind_check
    CHECK (kind IN ('model_turn', 'tool_exec', 'web_exec', 'outputs_harvest', 'mcp_exec', 'idle_outputs_harvest'));

-- Enforce the shared slot even at a transaction isolation level whose older
-- snapshot cannot see a concurrent producer after taking the session lock.
CREATE UNIQUE INDEX work_items_live_harvest_idx
    ON work_items (session_id, thread_id) NULLS NOT DISTINCT
    WHERE kind IN ('outputs_harvest', 'idle_outputs_harvest') AND state IN ('queued', 'starting', 'active');

-- The two dispatch keys share one live harvest. Older producers still target
-- the original (session, thread, kind) index in ON CONFLICT. Serialize inserts
-- on the same session lock used by harvest settlement, including a producer
-- that calls the queue outside a settlement transaction.
CREATE FUNCTION dedup_outputs_harvest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM sessions WHERE id = NEW.session_id FOR NO KEY UPDATE;
    IF EXISTS (
        SELECT 1 FROM work_items
        WHERE session_id = NEW.session_id AND thread_id IS NOT DISTINCT FROM NEW.thread_id
          AND kind IN ('outputs_harvest', 'idle_outputs_harvest')
          AND state IN ('queued', 'starting', 'active')
    ) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER dedup_outputs_harvest BEFORE INSERT ON work_items
    FOR EACH ROW WHEN (NEW.kind IN ('outputs_harvest', 'idle_outputs_harvest')
                       AND NEW.state IN ('queued', 'starting', 'active'))
    EXECUTE FUNCTION dedup_outputs_harvest();

-- Older producers still insert a tagged outputs_harvest. Normalize both their
-- inserts and queued retries. Keep archive markers visible to existing reapers
-- from enqueue until settlement.
CREATE FUNCTION route_idle_harvest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.metadata := NEW.metadata || '{"chain_grading":false}';
    IF NEW.metadata @> '{"archive_harvest":true}' THEN
        NEW.kind := 'outputs_harvest';
        NEW.state := 'starting';
    ELSE
        NEW.kind := 'idle_outputs_harvest';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER route_idle_harvest BEFORE INSERT OR UPDATE OF state ON work_items
    FOR EACH ROW WHEN (NEW.state = 'queued' AND (NEW.kind = 'idle_outputs_harvest'
                       OR (NEW.kind = 'outputs_harvest' AND NEW.metadata @> '{"chain_grading":false}')))
    EXECUTE FUNCTION route_idle_harvest();

-- Reclassify explicit idle work already in flight. The row retains its ID and
-- lease deadline. An old claimant that loses settlement can discard its staged
-- files, and an upgraded executor can recover the row when the lease expires.
UPDATE work_items SET state = CASE state WHEN 'active' THEN 'starting' ELSE state END
WHERE kind = 'outputs_harvest' AND state IN ('queued', 'active')
  AND metadata @> '{"chain_grading":false}';
