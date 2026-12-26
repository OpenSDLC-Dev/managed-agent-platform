-- The issuer and rule are separate revocation boundaries. Replacing either
-- invalidates the entire generation, including tokens on other replicas.
CREATE TABLE federation_issuers (
    id text PRIMARY KEY,
    name text NOT NULL,
    issuer_url text NOT NULL UNIQUE CHECK (octet_length(issuer_url) BETWEEN 1 AND 2048),
    jwks jsonb NOT NULL,
    max_jwt_lifetime_seconds integer NOT NULL DEFAULT 3600 CHECK (max_jwt_lifetime_seconds BETWEEN 1 AND 176400),
    check_jti boolean NOT NULL DEFAULT true,
    enabled boolean NOT NULL DEFAULT true,
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT statement_timestamp()
);

CREATE TABLE federation_rules (
    id text PRIMARY KEY,
    name text NOT NULL,
    issuer_id text NOT NULL REFERENCES federation_issuers(id),
    principal_id text NOT NULL REFERENCES principals(id),
    workspace_id text NOT NULL REFERENCES workspaces(id),
    scope text NOT NULL CHECK (scope IN ('workspace:inference','workspace:developer','org:admin')),
    matcher jsonb NOT NULL CHECK (jsonb_typeof(matcher) = 'object' AND coalesce(matcher->>'audience','') <> ''),
    environment_ids text[] NOT NULL DEFAULT '{}',
    token_lifetime_seconds integer NOT NULL DEFAULT 3600 CHECK (token_lifetime_seconds BETWEEN 60 AND 86400),
    enabled boolean NOT NULL DEFAULT true,
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    CHECK (scope = 'org:admin' OR cardinality(environment_ids) = 0)
);
CREATE INDEX federation_issuer_rules ON federation_rules(issuer_id);
CREATE INDEX federation_account_rules ON federation_rules(principal_id,workspace_id);

-- Key replay protection by the exact issuer URL. Replacing a rule, or
-- deleting and recreating an issuer, must not free a still-valid JWT.
CREATE TABLE federation_assertions (
    issuer_url text NOT NULL,
    jti_hash bytea NOT NULL CHECK (octet_length(jti_hash)=32),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (issuer_url,jti_hash)
);
CREATE INDEX federation_assertion_expiry ON federation_assertions(expires_at);

CREATE TABLE federation_tokens (
    access_hash text PRIMARY KEY,
    rule_id text NOT NULL REFERENCES federation_rules(id) ON DELETE CASCADE,
    rule_revision bigint NOT NULL,
    issuer_revision bigint NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX federation_token_rule ON federation_tokens(rule_id);
CREATE INDEX federation_token_expiry ON federation_tokens(expires_at);

CREATE FUNCTION advance_federation_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.revision := OLD.revision + 1;
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END $$;
CREATE TRIGGER advance_issuer_revision BEFORE UPDATE ON federation_issuers
    FOR EACH ROW EXECUTE FUNCTION advance_federation_revision();
CREATE TRIGGER advance_rule_revision BEFORE UPDATE ON federation_rules
    FOR EACH ROW EXECUTE FUNCTION advance_federation_revision();

-- Retire only grants that ceased to be effective. This includes an inherited
-- workspace grant lost on organization demotion. Serialize the two kinds of
-- edits on the affected rules, then read current permissions after any wait.
-- One account edit can replace inherited membership with an explicit grant.
-- Check the final roles at commit so the gap between statements does not
-- retire credentials whose permissions were continuous.
CREATE FUNCTION retire_federation_grants() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    account text;
    space text;
BEGIN
    IF TG_TABLE_NAME = 'principals' THEN
        account := OLD.id;
    ELSE
        account := OLD.principal_id;
        space := OLD.workspace_id;
    END IF;
    PERFORM id FROM federation_rules
     WHERE principal_id=account AND (space IS NULL OR workspace_id=space)
     ORDER BY id FOR UPDATE;
    IF NOT FOUND THEN RETURN NULL; END IF;
    UPDATE federation_rules r SET revision=r.revision+1
     WHERE r.principal_id=account AND (space IS NULL OR r.workspace_id=space)
       AND NOT EXISTS (
            SELECT 1 FROM principals p
             WHERE p.id=r.principal_id AND p.org_id='default' AND p.kind='service_account'
               AND p.status='active' AND p.role IN ('developer','admin')
               AND CASE
                    WHEN cardinality(r.environment_ids)>0 THEN workspace_role(p.id,r.workspace_id)='admin'
                    WHEN r.scope='org:admin' THEN p.role='admin'
                    ELSE workspace_role(p.id,r.workspace_id) IN ('admin','developer','limited_developer')
               END
       );
    RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER retire_principal_federation_grants AFTER UPDATE OF role,status,kind ON principals
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (OLD.kind='service_account' AND
        (OLD.role,OLD.status,OLD.kind) IS DISTINCT FROM (NEW.role,NEW.status,NEW.kind))
    EXECUTE FUNCTION retire_federation_grants();
CREATE CONSTRAINT TRIGGER retire_workspace_federation_grants AFTER DELETE OR UPDATE OF role ON workspace_memberships
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION retire_federation_grants();

-- Keep the worker protocol and credential lookup identical for old readers.
-- A fleet key carries its parent's absolute expiry and only that rule's keys
-- are retired in the same transaction as a loss of authority.
ALTER TABLE environment_keys ADD COLUMN federation_rule_id text REFERENCES federation_rules(id);
CREATE INDEX environment_key_federation_rule ON environment_keys(federation_rule_id)
    WHERE federation_rule_id IS NOT NULL AND revoked_at IS NULL;

CREATE FUNCTION revoke_fleet_keys() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'federation_rules' THEN
        UPDATE environment_keys SET revoked_at=clock_timestamp()
         WHERE federation_rule_id=OLD.id AND revoked_at IS NULL;
    ELSIF TG_TABLE_NAME = 'federation_issuers' THEN
        UPDATE environment_keys k SET revoked_at=clock_timestamp()
          FROM federation_rules r
         WHERE k.federation_rule_id=r.id AND r.issuer_id=OLD.id AND k.revoked_at IS NULL;
    ELSE
        UPDATE environment_keys SET revoked_at=clock_timestamp()
         WHERE workspace_id=OLD.workspace_id AND environment_id=OLD.id
           AND federation_rule_id IS NOT NULL AND revoked_at IS NULL;
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER revoke_fleet_keys_on_rule_edit AFTER UPDATE ON federation_rules
    FOR EACH ROW EXECUTE FUNCTION revoke_fleet_keys();
CREATE TRIGGER revoke_fleet_keys_on_issuer_edit AFTER UPDATE ON federation_issuers
    FOR EACH ROW EXECUTE FUNCTION revoke_fleet_keys();
CREATE TRIGGER revoke_fleet_keys_on_environment_archive AFTER UPDATE OF archived_at ON environments
    FOR EACH ROW WHEN (OLD.archived_at IS NULL AND NEW.archived_at IS NOT NULL)
    EXECUTE FUNCTION revoke_fleet_keys();
