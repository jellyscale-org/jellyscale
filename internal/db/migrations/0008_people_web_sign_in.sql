-- Web sign-ins keep the page key's hash on the device row and the pending
-- sign-in's hash on the one-time code row so a web code cannot be redeemed
-- without the browser's pending cookie or turned into a native credential.

ALTER TABLE devices ADD COLUMN page_key_hash bytea;
ALTER TABLE devices ADD CONSTRAINT devices_web_page_key
    CHECK ((app = 'web') = (page_key_hash IS NOT NULL));

ALTER TABLE sign_in_codes ADD COLUMN pending_hash bytea;
ALTER TABLE sign_in_codes ADD CONSTRAINT sign_in_codes_web_pending
    CHECK ((app = 'web') = (pending_hash IS NOT NULL));
