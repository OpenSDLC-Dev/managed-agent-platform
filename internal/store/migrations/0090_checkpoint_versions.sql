SET LOCAL lock_timeout = '2s';

-- Queue the displaced immutable object in the same transaction as its
-- marker. This also covers a control plane still using the legacy delete.
-- The reusable checkpoint.tar.gz key stays under the legacy delete path.
CREATE FUNCTION retire_checkpoint_version() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.blob_key = OLD.blob_key THEN
        RETURN NULL;
    END IF;
    IF starts_with(OLD.blob_key, 'workspace/' || OLD.session_id || '/checkpoints/') THEN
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
