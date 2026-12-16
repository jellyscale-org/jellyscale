-- A profile's display name, the only profile fact its account's signed-in
-- devices list. Existing profiles take their account's name; new profiles are
-- named by the sign-in that makes them. Additive and forward-only: an earlier
-- release neither reads nor writes the column (its inserts take the default),
-- so minimum_revision is not raised.
ALTER TABLE profiles ADD COLUMN name text NOT NULL DEFAULT '';
UPDATE profiles SET name = accounts.name
FROM accounts
WHERE profiles.account_id = accounts.id AND profiles.name = '';
