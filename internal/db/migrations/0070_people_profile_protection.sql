-- Optional household PIN guard, limited/protected profile state, browser-only
-- fresh OIDC management period, and shared-device idle fallback.
--
-- The PIN is a household guard to keep children out of unrestricted profiles on
-- shared household devices, not authentication; external OIDC sign-in remains
-- authentication.
--
-- Additive and forward-only: existing accounts have pin_hash = NULL, existing
-- profiles keep limited = false, and existing devices keep pin_required = false,
-- shared = false, and management_until = NULL. Earlier releases ignore these
-- columns, so minimum_revision is not raised. Rolling upgrades should finish
-- before enabling a PIN on an account.

ALTER TABLE accounts
    ADD COLUMN pin_hash text,
    ADD COLUMN pin_failed_attempts integer NOT NULL DEFAULT 0 CHECK (pin_failed_attempts >= 0),
    ADD COLUMN pin_locked_until timestamptz,
    ADD COLUMN pin_updated_at timestamptz;

ALTER TABLE profiles
    ADD COLUMN limited boolean NOT NULL DEFAULT false;

ALTER TABLE devices
    ADD COLUMN pin_required boolean NOT NULL DEFAULT false,
    ADD COLUMN shared boolean NOT NULL DEFAULT false,
    ADD COLUMN last_active_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN management_until timestamptz;

ALTER TABLE tv_sign_ins
    ADD COLUMN approved_pin_verified boolean NOT NULL DEFAULT false;

ALTER TABLE sign_in_codes DROP CONSTRAINT sign_in_codes_tv_approval;
ALTER TABLE sign_in_codes DROP CONSTRAINT sign_in_codes_pending;
ALTER TABLE sign_in_codes ADD CONSTRAINT sign_in_codes_purpose
    CHECK ((app = 'tv-approval') = (tv_code IS NOT NULL));
ALTER TABLE sign_in_codes ADD CONSTRAINT sign_in_codes_pending
    CHECK ((app IN ('web', 'tv-approval', 'management')) = (pending_hash IS NOT NULL));
