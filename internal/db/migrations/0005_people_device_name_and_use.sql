ALTER TABLE devices ADD COLUMN name text;
ALTER TABLE devices ADD COLUMN last_used_at timestamptz;
UPDATE devices SET last_used_at = created_at;
ALTER TABLE devices ALTER COLUMN last_used_at SET DEFAULT now(), ALTER COLUMN last_used_at SET NOT NULL;
