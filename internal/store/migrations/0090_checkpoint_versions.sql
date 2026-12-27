SET LOCAL lock_timeout = '2s';

-- Queue the displaced immutable object in the same transaction as its
-- marker. This also covers a control plane still using the legacy delete.
-- The reusable checkpoint.tar.gz key stays under the legacy delete path.
CREATE FUNCTION retire_checkpoint_version() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    version_prefix text := 'workspace/' || OLD.session_id || '/checkpoints/';
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.blob_key = OLD.blob_key THEN
        RETURN NULL;
    END IF;
    IF starts_with(OLD.blob_key, version_prefix) THEN
        -- An old executor can finish its reusable-key upload after another
        -- writer has published a version. Fail the upsert explicitly. The old
        -- reaper interprets zero affected rows as permission to tear down.
        IF TG_OP = 'UPDATE' AND NOT starts_with(NEW.blob_key, version_prefix) THEN
            RAISE check_violation USING MESSAGE = 'a versioned checkpoint requires an upgraded executor';
        END IF;
        INSERT INTO pending_object_deletes (object_key) VALUES (OLD.blob_key)
        ON CONFLICT (object_key) DO NOTHING;
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER session_checkpoints_retire_version
AFTER DELETE OR UPDATE OF blob_key ON session_checkpoints
FOR EACH ROW EXECUTE FUNCTION retire_checkpoint_version();

SET LOCAL lock_timeout TO DEFAULT;
