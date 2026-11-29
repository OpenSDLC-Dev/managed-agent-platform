-- All amounts use exact numeric units: 3,600,000,000 units per USD.
-- A token at $1/MTok is 3600 units, a microsecond at $1/hour is one.
ALTER TABLE sessions ADD COLUMN cost_tracked boolean NOT NULL DEFAULT false,
    ADD COLUMN budget_price_unknown boolean NOT NULL DEFAULT false;
ALTER TABLE sessions ALTER COLUMN cost_tracked SET DEFAULT true;
ALTER TABLE session_threads ADD COLUMN cost_tracked boolean NOT NULL DEFAULT false;
ALTER TABLE session_threads ALTER COLUMN cost_tracked SET DEFAULT true;
ALTER TABLE deployments ADD COLUMN budget_usd_cents text
    CHECK (budget_usd_cents COLLATE "C" ~ '^[1-9][0-9]*$');

-- Only routing names are published by the brain. A JSON null marks a direct
-- provider, an empty string passes the agent model through to the gateway.
CREATE TABLE session_billing_routes (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    routes jsonb NOT NULL CHECK (jsonb_typeof(routes)='object')
);

-- Tariff revisions are append-only. NULL is unpriced, explicitly zero is free.
CREATE TABLE modelgateway.session_tariffs (
    effective_at timestamptz PRIMARY KEY DEFAULT clock_timestamp(),
    runtime_usd_per_hour numeric CHECK (runtime_usd_per_hour >= 0 AND runtime_usd_per_hour < 'Infinity'),
    search_usd_per_request numeric CHECK (search_usd_per_request >= 0 AND search_usd_per_request < 'Infinity')
);

CREATE TABLE session_cost_entries (
    workspace_id text NOT NULL,
    session_id text NOT NULL,
    thread_id text,
    kind text NOT NULL CHECK (kind IN ('model','runtime','web_search','web_fetch')),
    source_id text NOT NULL,
    gateway_request text,
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    rates jsonb NOT NULL,
    quantities jsonb,
    units numeric CHECK (units >= 0 AND units < 'Infinity'),
    settled boolean NOT NULL DEFAULT false,
    PRIMARY KEY (session_id,kind,source_id),
    FOREIGN KEY (workspace_id,session_id) REFERENCES sessions(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX session_cost_entries_thread ON session_cost_entries(session_id,thread_id);

CREATE INDEX session_cost_unsettled_models ON session_cost_entries(session_id,thread_id) WHERE kind='model' AND NOT settled;

-- A caller can disappear after upstream admission. Its unknown observation
-- participates in enforcement until that same call supplies a receipt.
CREATE FUNCTION session_cost_has_orphan(sid text, thread text)
RETURNS boolean LANGUAGE sql VOLATILE AS $$
    SELECT EXISTS (SELECT FROM session_cost_entries x WHERE x.session_id=sid AND x.kind='model' AND NOT x.settled
        AND (thread='' OR x.thread_id=thread)
        AND NOT EXISTS (SELECT FROM work_items w WHERE w.id=split_part(x.source_id,'/',1) AND w.session_id=sid
            AND w.inference_generation::text=split_part(x.source_id,'/',2) AND w.state='active'
            AND w.lease_expires_at>clock_timestamp()))
$$;

-- Open runtime uses the same boundaries as the aggregate session clock.
-- The first row accounts for time before the first configured tariff, if any.
CREATE FUNCTION session_runtime_parts(opened timestamptz, closed timestamptz)
RETURNS TABLE (starts timestamptz, ends timestamptz, usd numeric)
LANGUAGE sql STABLE AS $$
    WITH changes(t,rate) AS (
        SELECT opened, (SELECT runtime_usd_per_hour FROM modelgateway.session_tariffs
                        WHERE effective_at <= opened ORDER BY effective_at DESC LIMIT 1)
        UNION ALL
        SELECT effective_at,runtime_usd_per_hour FROM modelgateway.session_tariffs
        WHERE effective_at > opened AND effective_at < closed
    )
    SELECT t, lead(t,1,closed) OVER (ORDER BY t), rate FROM changes
    WHERE opened IS NOT NULL AND closed > opened
$$;

CREATE TABLE session_cost_totals (
    session_id text NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    scope_thread text NOT NULL,
    units numeric NOT NULL,
    unknown_count bigint NOT NULL,
    searches bigint NOT NULL,
    fetches bigint NOT NULL,
    PRIMARY KEY (session_id,scope_thread)
);

CREATE FUNCTION accumulate_session_cost() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.settled AND (TG_OP='INSERT' OR NOT OLD.settled) THEN
        INSERT INTO session_cost_totals(session_id,scope_thread,units,unknown_count,searches,fetches)
        SELECT NEW.session_id, scope, coalesce(NEW.units,0), (NEW.units IS NULL)::int,
            (NEW.kind='web_search')::int, (NEW.kind='web_fetch')::int
        FROM unnest(CASE WHEN NEW.thread_id IS NULL THEN ARRAY[''] ELSE ARRAY['',NEW.thread_id] END) AS scope
        ON CONFLICT (session_id,scope_thread) DO UPDATE
        SET units=session_cost_totals.units+EXCLUDED.units,
            unknown_count=session_cost_totals.unknown_count+EXCLUDED.unknown_count,
            searches=session_cost_totals.searches+EXCLUDED.searches, fetches=session_cost_totals.fetches+EXCLUDED.fetches;
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER session_cost_settlement AFTER INSERT OR UPDATE OF settled ON session_cost_entries
    FOR EACH ROW EXECUTE FUNCTION accumulate_session_cost();

-- Unknown rates matter only for quantities that were actually consumed.
CREATE FUNCTION token_cost_units(q jsonb, rates jsonb) RETURNS numeric LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE WHEN q IS NULL OR q->>'incomplete'='true' OR rates->>'currency' IS DISTINCT FROM 'USD'
        OR bool_or(n>0 AND price IS NULL) THEN NULL ELSE sum(n*coalesce(price,0))*3600 END
    FROM (VALUES
        ((q->>'input_tokens')::numeric,(rates->>'input')::numeric),
        ((q->>'output_tokens')::numeric,(rates->>'output')::numeric),
        ((q->>'cache_read_input_tokens')::numeric,(rates->>'cache_read')::numeric),
        ((q#>>'{cache_creation,ephemeral_5m_input_tokens}')::numeric,(rates->>'cache_write')::numeric),
        ((q#>>'{cache_creation,ephemeral_1h_input_tokens}')::numeric,(rates->>'cache_write')::numeric)
    ) AS components(n,price)
$$;

-- Open-interval reads and model admission share exact quantities and the same
-- test for missing observations. Historical wire projections survive until a
-- new observation changes their knownness.
CREATE FUNCTION session_cost_snapshot(sid text, scope text, opened timestamptz, as_of timestamptz)
RETURNS TABLE (units numeric, unknown boolean, observed boolean, searches bigint, fetches bigint, price_unknown boolean)
LANGUAGE sql STABLE AS $$
    WITH runtime AS (
            SELECT sum(extract(epoch FROM ends-starts)*1000000*usd) AS units,
                   count(*) FILTER (WHERE usd IS NULL) AS missing, count(*) AS parts
            FROM session_runtime_parts(opened,as_of) WHERE scope=''
        ), amount AS (
            SELECT coalesce(t.units,0)+coalesce(r.units,0) AS units,
              coalesce(t.unknown_count,0)>0 OR r.missing>0 OR orphan.missing OR
              NOT (CASE WHEN scope='' THEN s.cost_tracked ELSE coalesce(th.cost_tracked,false) END) AS unknown,
              t.session_id IS NOT NULL OR r.parts>0 OR orphan.missing AS observed,
              coalesce(t.searches,0) AS searches, coalesce(t.fetches,0) AS fetches, s.budget_price_unknown
            FROM sessions s CROSS JOIN runtime r CROSS JOIN LATERAL (SELECT session_cost_has_orphan(s.id,scope) AS missing) orphan
            LEFT JOIN session_cost_totals t ON t.session_id=s.id AND t.scope_thread=scope
            LEFT JOIN session_threads th ON th.session_id=s.id AND th.id=scope
            WHERE s.id=sid
        )
    SELECT * FROM amount
$$;

CREATE FUNCTION session_cost_usage(stored jsonb, sid text, scope text, opened timestamptz)
RETURNS jsonb LANGUAGE sql STABLE AS $$
    SELECT CASE WHEN NOT observed THEN stored
                WHEN unknown THEN stored-'list_cost'
                ELSE jsonb_set(stored,'{list_cost}',jsonb_build_object('amount',div(units+18000000,36000000)::text,'currency','USD')) END
    FROM session_cost_snapshot(sid,scope,opened,statement_timestamp())
$$;
