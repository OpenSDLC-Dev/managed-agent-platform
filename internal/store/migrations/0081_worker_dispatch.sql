-- Scope the opt-in to a single handout, including when a pre-0081
-- replica replaces the work ID without clearing this field.
-- A failed settlement yields its position without extending the lease.
ALTER TABLE work_items
    ADD COLUMN dispatch_work_id text,
    ADD COLUMN recovery_deferred_at timestamptz;
