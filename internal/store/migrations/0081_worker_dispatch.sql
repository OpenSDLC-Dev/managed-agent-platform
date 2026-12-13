-- A worker opts in per acknowledged lease. Existing and unacknowledged
-- leases remain conservative until the next handout.
ALTER TABLE work_items ADD COLUMN reports_dispatch boolean NOT NULL DEFAULT false;
