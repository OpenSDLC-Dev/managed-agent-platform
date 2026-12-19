-- Earlier sessions have no history. Use the policy in effect at upgrade.
-- Missing networking must remain unrecognized, even after an environment edit.
ALTER TABLE sessions ADD COLUMN networking jsonb;

UPDATE sessions s SET networking = coalesce(e.config->'networking', '{}'::jsonb)
FROM environments e
WHERE (e.workspace_id, e.id) = (s.workspace_id, s.environment_id);

ALTER TABLE sessions ALTER COLUMN networking SET NOT NULL;

-- This also covers inserts by older API binaries during the upgrade. A
-- simultaneous environment update is ordered before or after creation.
CREATE FUNCTION capture_session_networking() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    SELECT e.config->'networking' INTO NEW.networking
    FROM environments e
    WHERE (e.workspace_id, e.id) = (NEW.workspace_id, NEW.environment_id)
    FOR SHARE;
    NEW.networking := coalesce(NEW.networking, '{}'::jsonb);
    RETURN NEW;
END $$;

CREATE TRIGGER capture_session_networking BEFORE INSERT ON sessions
    FOR EACH ROW EXECUTE FUNCTION capture_session_networking();

-- Packages remain live. Self-hosted workers keep their own network policy.
CREATE FUNCTION session_environment_config(config jsonb, networking jsonb)
    RETURNS jsonb LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT CASE WHEN config->>'type' = 'cloud'
        THEN jsonb_set(config, '{networking}', networking)
        ELSE config END
$$;
