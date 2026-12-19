-- Keep one counter per organization and request class, shared by all
-- control planes. Each 60-second window starts on the first request.
CREATE TABLE management_rate_windows (
    org_id text NOT NULL,
    bucket text NOT NULL,
    window_start timestamptz NOT NULL DEFAULT '-infinity',
    requests integer NOT NULL DEFAULT 0 CHECK (requests >= 0),
    PRIMARY KEY (org_id, bucket)
);

CREATE FUNCTION take_management_request(org text, category text, quota integer)
RETURNS TABLE(remaining integer, resets_at timestamptz, retry_after integer)
LANGUAGE plpgsql AS $$
DECLARE
    started timestamptz;
    observed timestamptz;
    used integer;
BEGIN
    INSERT INTO management_rate_windows(org_id, bucket) VALUES (org, category)
        ON CONFLICT DO NOTHING;
    SELECT window_start, requests INTO STRICT started, used FROM management_rate_windows
        WHERE org_id = org AND bucket = category FOR UPDATE;

    -- A request can wait across a minute boundary or run in an older
    -- deployment transaction. Only the time after acquiring the lock counts.
    observed := clock_timestamp();
    IF started + interval '1 minute' <= observed THEN
        started := observed;
        used := 0;
    END IF;
    resets_at := started + interval '1 minute';
    IF used >= quota THEN
        remaining := 0;
        retry_after := greatest(1, ceil(extract(epoch FROM resets_at - observed))::integer);
    ELSE
        UPDATE management_rate_windows SET window_start = started, requests = used + 1
            WHERE org_id = org AND bucket = category;
        remaining := quota - used - 1;
        retry_after := 0;
    END IF;
    RETURN NEXT;
END $$;
