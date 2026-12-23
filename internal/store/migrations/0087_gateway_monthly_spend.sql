-- History did not identify currencies. Never reprice it from today's catalogue.
SET LOCAL lock_timeout = '2s';
-- Existing rows have NULL currency. Check new writes without scanning the ledger.
ALTER TABLE modelgateway.usage
    ADD COLUMN cost_currency text,
    ADD CONSTRAINT usage_cost_currency CHECK (cost_currency COLLATE "C" ~ '^[A-Z]{3}$') NOT VALID;

CREATE TABLE modelgateway.spend_limits (
    org_id text PRIMARY KEY,
    limit_minor bigint CHECK (limit_minor >= 0)
);

-- A receipt contains the original completion time and exact charge, with
-- no request content. Its identity belongs to this table only. Moving it
-- into usage and both rollups is one transaction, even after a restart.
CREATE TABLE modelgateway.pending_usage (
    LIKE modelgateway.usage INCLUDING IDENTITY,
    PRIMARY KEY (id),
    FOREIGN KEY (workspace_id) REFERENCES workspaces(id)
);
CREATE INDEX pending_usage_workspace_idx ON modelgateway.pending_usage (workspace_id, id);

-- Keep settled monthly charges when the request retention job trims the ledger.
CREATE TABLE modelgateway.monthly_spend (
    org_id text NOT NULL,
    month_start date NOT NULL,
    cost_cny numeric NOT NULL CHECK (cost_cny >= 0 AND cost_cny < 'Infinity'::numeric),
    PRIMARY KEY (org_id, month_start)
);
-- Roll up the same transaction that records usage. Count-token requests
-- have no billable usage, even when a provider supplies counters.
CREATE FUNCTION modelgateway.rollup_monthly_spend() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO modelgateway.monthly_spend AS m(org_id, month_start, cost_cny)
    SELECT org_id, date_trunc('month', NEW.created_at AT TIME ZONE 'UTC')::date, NEW.cost
      FROM workspaces WHERE id=NEW.workspace_id
    ON CONFLICT (org_id, month_start) DO UPDATE SET cost_cny=m.cost_cny+EXCLUDED.cost_cny;
    RETURN NULL;
END $$;

CREATE TRIGGER settle_monthly_spend AFTER INSERT ON modelgateway.usage
    FOR EACH ROW WHEN (NEW.cost_currency='CNY' AND NEW.cost > 0 AND NEW.endpoint <> 'count_tokens')
    EXECUTE FUNCTION modelgateway.rollup_monthly_spend();
SET LOCAL lock_timeout TO DEFAULT;
