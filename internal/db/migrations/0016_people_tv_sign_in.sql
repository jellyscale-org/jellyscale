-- A TV signs in by showing a short code that a signed-in person approves. The
-- code alone signs no one in: the TV collects its sign-in with a verifier only
-- it holds, kept here as its SHA-256. An ended code is kept 10 minutes, so that
-- trying it again is no miss. A browser approving one proves who the
-- person is just then with a proof row in sign_in_codes, bound to the code.

CREATE TABLE tv_sign_ins (
    code text PRIMARY KEY,               -- the normalised code; alone it signs no one in
    challenge bytea NOT NULL,            -- SHA-256 of the TV's verifier
    app text NOT NULL,
    name text,
    expires_at timestamptz NOT NULL,
    approved_account uuid REFERENCES accounts,
    approved_profile uuid REFERENCES profiles
);
CREATE INDEX tv_sign_ins_expires_idx ON tv_sign_ins (expires_at);

ALTER TABLE sign_in_codes ADD COLUMN tv_code text;
ALTER TABLE sign_in_codes ADD CONSTRAINT sign_in_codes_tv_approval
    CHECK ((app = 'tv-approval') = (tv_code IS NOT NULL));
-- 0008's web_pending allowed a pending hash only on web rows; a proof row has one too.
ALTER TABLE sign_in_codes DROP CONSTRAINT sign_in_codes_web_pending;
ALTER TABLE sign_in_codes ADD CONSTRAINT sign_in_codes_pending
    CHECK ((app IN ('web', 'tv-approval')) = (pending_hash IS NOT NULL));

-- A code tried that matched no TV, counted once against the account that tried it.
CREATE TABLE tv_code_misses (account_id uuid NOT NULL REFERENCES accounts, code text NOT NULL, at timestamptz NOT NULL);
CREATE INDEX tv_code_misses_idx ON tv_code_misses (account_id, at);
