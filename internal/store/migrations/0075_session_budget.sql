-- Current shared session cap. Existing and newly unbudgeted sessions have NULL.
ALTER TABLE sessions ADD COLUMN budget_usd_cents text
    CHECK (budget_usd_cents COLLATE "C" ~ '^[1-9][0-9]*$');
