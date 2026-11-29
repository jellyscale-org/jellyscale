-- Who signs in, their profile and signed-in devices, and what is kept to notice
-- a removal at the identity provider. Credentials and codes are stored only as
-- hashes, and provider tokens only sealed under a key that is not in here.

CREATE TABLE accounts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    issuer text NOT NULL,
    subject text NOT NULL,
    -- For the operator's list. Nothing is ever matched on them.
    name text NOT NULL DEFAULT '',
    email text NOT NULL DEFAULT '',
    state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'off')),
    -- What the provider last sent.
    groups text[] NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (issuer, subject)
);

CREATE TABLE profiles (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id uuid NOT NULL REFERENCES accounts,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX profiles_account_idx ON profiles (account_id);

CREATE TABLE devices (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id uuid NOT NULL REFERENCES accounts,
    profile_id uuid NOT NULL REFERENCES profiles,
    app text NOT NULL,
    issuer text NOT NULL,
    client_id text NOT NULL,
    credential_hash bytea NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX devices_account_idx ON devices (account_id);

CREATE TABLE provider_grants (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id uuid NOT NULL REFERENCES accounts,
    issuer text NOT NULL,
    client_id text NOT NULL,
    refresh_sealed bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    check_at timestamptz NOT NULL,
    failing_since timestamptz,
    -- The seal key doesn't open it, so it can't be checked. Recorded so that the
    -- operator's commands, which hold no secret, can say so.
    unopened boolean NOT NULL DEFAULT false
);
CREATE INDEX provider_grants_account_idx ON provider_grants (account_id);
CREATE INDEX provider_grants_check_idx ON provider_grants (check_at);

-- One-time codes between the provider's return and the app's device request.
CREATE TABLE sign_in_codes (
    code_hash bytea PRIMARY KEY,
    account_id uuid NOT NULL REFERENCES accounts,
    app text NOT NULL,
    challenge text NOT NULL,
    refresh_sealed bytea NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX sign_in_codes_account_idx ON sign_in_codes (account_id);
