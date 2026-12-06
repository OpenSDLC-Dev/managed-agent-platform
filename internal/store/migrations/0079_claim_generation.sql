ALTER TABLE work_items ADD COLUMN claim_generation bigint NOT NULL DEFAULT 0;

-- Claim sets state on every hand-out, even active -> active and starting ->
-- starting reclaims. Renewals only set the expiry and updated_at. This trigger
-- also fences new holders when an older binary performs the next claim.
CREATE FUNCTION advance_claim_generation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.claim_generation := OLD.claim_generation + 1;
    RETURN NEW;
END
$$;

CREATE TRIGGER advance_claim_generation BEFORE UPDATE OF state ON work_items
    FOR EACH ROW WHEN (NEW.state IN ('active', 'starting'))
    EXECUTE FUNCTION advance_claim_generation();
