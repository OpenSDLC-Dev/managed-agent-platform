-- Scope the opt-in to a single handout, including when a pre-0081
-- replica replaces the work ID without clearing this field.
ALTER TABLE work_items ADD COLUMN dispatch_work_id text;
