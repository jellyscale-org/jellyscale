-- One falling-behind warning per stall: a playback row remembers that it has
-- warned while film stays buffered ahead, so every replica suppresses repeats
-- until a spanned report shows it recovered. Additive and forward-only.

ALTER TABLE playbacks ADD COLUMN behind_warned_at timestamptz;
