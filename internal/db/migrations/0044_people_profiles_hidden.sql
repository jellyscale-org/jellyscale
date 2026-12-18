-- A person an account's device removed is hidden, not deleted: hidden_at is when
-- that happened, and NULL for everyone still listed. A hidden person keeps their
-- name, which stays taken within the account, and their history, preferences and
-- kept track picks until the operator purges them.
--
-- Additive and forward-only: an earlier release neither reads nor writes the
-- column, so minimum_revision is not raised. Until every replica is upgraded, an
-- earlier one still lists a hidden person and lets a device select them, and a
-- rollback shows hidden people again; nothing is lost either way.
ALTER TABLE profiles ADD COLUMN hidden_at timestamptz;
