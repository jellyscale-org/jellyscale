-- Per-profile title, show, season, and episode approvals/blocks and account
-- approval for "new accounts see nothing".
--
-- Additive and forward-only: existing accounts receive approved = true so no
-- existing viewer loses access during a rolling upgrade. Earlier releases
-- ignore these columns and tables, so minimum_revision is not raised.

ALTER TABLE accounts
    ADD COLUMN approved boolean NOT NULL DEFAULT true;

-- Explicit per-profile decision on a canonical title (film, show, season, or
-- episode) or merged alias. An explicit 'block' always wins over any approval.
CREATE TABLE profile_title_approvals (
    profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    title_id uuid NOT NULL REFERENCES items(id),
    decision text NOT NULL CHECK (decision IN ('approve', 'block')),
    decided_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (profile_id, title_id)
);

CREATE INDEX profile_title_approvals_title_idx ON profile_title_approvals (title_id);
CREATE INDEX profile_title_approvals_decided_idx ON profile_title_approvals (profile_id, decided_at DESC, title_id DESC);

-- Partial index so ending disallowed live playbacks by profile avoids scanning
-- seven days of ended playback rows.
CREATE INDEX playbacks_profile_live_idx ON playbacks (profile_id) WHERE ended_at IS NULL;

-- Version (reading_id) and source (media_sources.id) snapshots captured when a
-- title, show, or season is approved. Recording source_id lets an in-place file
-- replacement keep its approval; recording reading_id lets mirror copies of the
-- same version play; a new version added alongside an approved one has neither
-- and stays hidden and unplayable for limited profiles until reviewed.
CREATE TABLE profile_approved_versions (
    profile_id uuid NOT NULL,
    approval_title_id uuid NOT NULL,
    reading_id uuid NOT NULL,
    PRIMARY KEY (profile_id, approval_title_id, reading_id),
    FOREIGN KEY (profile_id, approval_title_id)
        REFERENCES profile_title_approvals (profile_id, title_id) ON DELETE CASCADE
);

CREATE TABLE profile_approved_sources (
    profile_id uuid NOT NULL,
    approval_title_id uuid NOT NULL,
    source_id uuid NOT NULL,
    PRIMARY KEY (profile_id, approval_title_id, source_id),
    FOREIGN KEY (profile_id, approval_title_id)
        REFERENCES profile_title_approvals (profile_id, title_id) ON DELETE CASCADE
);
