-- New sessions use yuan. An existing monetary observation or running interval
-- keeps its original denomination for reads, replay and outstanding work.
ALTER TABLE sessions RENAME COLUMN budget_usd_cents TO budget_minor;
ALTER TABLE sessions ADD COLUMN billing_currency text NOT NULL DEFAULT 'CNY'
    CHECK (billing_currency IN ('CNY','USD'));
UPDATE sessions s SET billing_currency='USD'
WHERE budget_minor IS NOT NULL OR running_since IS NOT NULL OR usage->'list_cost'->>'currency'='USD'
   OR EXISTS (SELECT FROM session_cost_entries e WHERE e.session_id=s.id)
   OR EXISTS (SELECT FROM session_threads t WHERE t.session_id=s.id AND t.usage->'list_cost'->>'currency'='USD');

ALTER TABLE deployments RENAME COLUMN budget_usd_cents TO budget_minor;
ALTER TABLE deployments ADD COLUMN budget_currency text NOT NULL DEFAULT 'CNY'
    CHECK (budget_currency IN ('CNY','USD'));
UPDATE deployments SET budget_currency='USD' WHERE budget_minor IS NOT NULL;

-- Prior revisions describe dollars. A CNY tariff becomes effective only when
-- the operator sets it, including an explicit zero for free service.
ALTER TABLE modelgateway.session_tariffs RENAME COLUMN runtime_usd_per_hour TO runtime_per_hour;
ALTER TABLE modelgateway.session_tariffs RENAME COLUMN search_usd_per_request TO search_per_request;
ALTER TABLE modelgateway.session_tariffs ADD COLUMN currency text NOT NULL DEFAULT 'USD'
    CHECK (currency IN ('CNY','USD'));
ALTER TABLE modelgateway.session_tariffs ALTER COLUMN currency SET DEFAULT 'CNY';
CREATE INDEX session_tariffs_currency_time ON modelgateway.session_tariffs(currency,effective_at DESC);

DROP FUNCTION session_cost_usage(jsonb,text,text,timestamptz);
DROP FUNCTION session_cost_snapshot(text,text,timestamptz,timestamptz);
DROP FUNCTION session_runtime_parts(timestamptz,timestamptz);
DROP FUNCTION token_cost_units(jsonb,jsonb);

CREATE FUNCTION session_runtime_parts(opened timestamptz, closed timestamptz, denomination text)
RETURNS TABLE (starts timestamptz, ends timestamptz, price numeric)
LANGUAGE sql STABLE AS $$
    WITH changes(t,rate) AS (
        SELECT opened, (SELECT runtime_per_hour FROM modelgateway.session_tariffs
                        WHERE currency=denomination AND effective_at <= opened ORDER BY effective_at DESC LIMIT 1)
        UNION ALL
        SELECT effective_at,runtime_per_hour FROM modelgateway.session_tariffs
        WHERE currency=denomination AND effective_at > opened AND effective_at < closed
    )
    SELECT t, lead(t,1,closed) OVER (ORDER BY t), rate FROM changes
    WHERE opened IS NOT NULL AND closed > opened
$$;

CREATE FUNCTION token_cost_units(q jsonb, rates jsonb, denomination text) RETURNS numeric LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE WHEN q IS NULL OR q->>'incomplete'='true' OR rates->>'currency' IS DISTINCT FROM denomination
        OR bool_or(n>0 AND price IS NULL) THEN NULL ELSE sum(n*coalesce(price,0))*3600 END
    FROM (VALUES
        ((q->>'input_tokens')::numeric,(rates->>'input')::numeric),
        ((q->>'output_tokens')::numeric,(rates->>'output')::numeric),
        ((q->>'cache_read_input_tokens')::numeric,(rates->>'cache_read')::numeric),
        ((q#>>'{cache_creation,ephemeral_5m_input_tokens}')::numeric,(rates->>'cache_write')::numeric),
        ((q#>>'{cache_creation,ephemeral_1h_input_tokens}')::numeric,(rates->>'cache_write')::numeric)
    ) AS components(n,price)
$$;

CREATE FUNCTION session_cost_snapshot(sid text, scope text, opened timestamptz, as_of timestamptz)
RETURNS TABLE (units numeric, unknown boolean, observed boolean, searches bigint, fetches bigint, price_unknown boolean, currency text)
LANGUAGE sql STABLE AS $$
    WITH account AS (
            SELECT id,billing_currency,budget_price_unknown,cost_tracked FROM sessions WHERE id=sid
        ), runtime AS (
            SELECT sum(extract(epoch FROM ends-starts)*1000000*price) AS units,
                   count(*) FILTER (WHERE price IS NULL) AS missing, count(*) AS parts
            FROM account CROSS JOIN LATERAL session_runtime_parts(opened,as_of,billing_currency) p WHERE scope=''
        ), amount AS (
            SELECT coalesce(t.units,0)+coalesce(r.units,0) AS units,
              coalesce(t.unknown_count,0)>0 OR r.missing>0 OR orphan.missing OR
              NOT (CASE WHEN scope='' THEN s.cost_tracked ELSE coalesce(th.cost_tracked,false) END) AS unknown,
              t.session_id IS NOT NULL OR r.parts>0 OR orphan.missing AS observed,
              coalesce(t.searches,0) AS searches, coalesce(t.fetches,0) AS fetches, s.budget_price_unknown, s.billing_currency
            FROM account s CROSS JOIN runtime r CROSS JOIN LATERAL (SELECT session_cost_has_orphan(s.id,scope) AS missing) orphan
            LEFT JOIN session_cost_totals t ON t.session_id=s.id AND t.scope_thread=scope
            LEFT JOIN session_threads th ON th.session_id=s.id AND th.id=scope
        )
    SELECT * FROM amount
$$;

CREATE FUNCTION session_cost_usage(stored jsonb, sid text, scope text, opened timestamptz)
RETURNS jsonb LANGUAGE sql STABLE AS $$
    SELECT CASE WHEN NOT observed THEN stored
                WHEN unknown THEN stored-'list_cost'
                ELSE jsonb_set(stored,'{list_cost}',jsonb_build_object('amount',div(units+18000000,36000000)::text,'currency',currency)) END
    FROM session_cost_snapshot(sid,scope,opened,statement_timestamp())
$$;
