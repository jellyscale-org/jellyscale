-- Interval-ordered operator status updates, unconfirmed status reporting,
-- and cluster-wide single-use pending sign-in tracking.

CREATE SEQUENCE accounts_groups_order_seq;
ALTER TABLE accounts ADD COLUMN groups_start_order bigint NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN groups_end_order bigint NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN groups_recheck boolean NOT NULL DEFAULT false;

ALTER TABLE provider_grants ADD COLUMN groups_unconfirmed boolean NOT NULL DEFAULT false;

CREATE TABLE used_sign_ins (
    pending_hash bytea PRIMARY KEY,
    expires_at timestamptz NOT NULL
);
CREATE INDEX used_sign_ins_expires_idx ON used_sign_ins (expires_at);
