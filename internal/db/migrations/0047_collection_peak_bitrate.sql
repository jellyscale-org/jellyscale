-- How heavy a film's heaviest four seconds are, so that Play can tell whether an
-- original already fits a viewer's cap. peak_bps counts every track and
-- video_peak_bps the picture alone, in bits per second over the heaviest
-- rolling four seconds. init_bytes is what a client takes in before the first
-- frame (an MP4's moov; a Matroska file's EBML header, Info, Tracks and Cues),
-- counted apart from the rate. peak_exact is true when the figures were counted
-- from every packet of the file, and false when a Matroska file's Cues only
-- bound them from above. All four are NULL until a film is read again, and for
-- a file with no index to measure them from (fragmented MP4, Matroska without
-- Cues): a figure that is not there is never taken for a low one.
--
-- peak_scans is the queue of the packet counts that make a bound exact: one row
-- for each reading whose figures are a bound and that a Play asked to have
-- counted, with the lease and retry columns the readers' claims use. A row with a reason is concluded without an exact
-- figure and is not claimed again until the film is read again.
--
-- Additive and forward-only: an earlier release neither reads nor writes the
-- columns or the table, so minimum_revision is not raised. A film an earlier
-- release reads again keeps the figures it has, which are those of the same
-- content, and one it reads for the first time has none until a later release
-- reads it again.
ALTER TABLE readings
    ADD COLUMN peak_bps bigint,
    ADD COLUMN video_peak_bps bigint,
    ADD COLUMN init_bytes bigint,
    ADD COLUMN peak_exact boolean,
    ADD CONSTRAINT readings_peak_check CHECK (
        num_nonnulls(peak_bps, video_peak_bps, init_bytes, peak_exact) = 0
        OR num_nulls(peak_bps, video_peak_bps, init_bytes, peak_exact) = 0
            AND peak_bps > 0 AND video_peak_bps BETWEEN 0 AND peak_bps AND init_bytes >= 0);

CREATE TABLE peak_scans (
    id uuid PRIMARY KEY REFERENCES readings (id) ON DELETE CASCADE,
    attempts integer NOT NULL DEFAULT 0,
    retry_at timestamptz,
    worker text,
    lease_expires_at timestamptz,
    reason text
);

-- Workers ask for a scan all the time, so each index holds only what one way of
-- being due can pick.
CREATE INDEX peak_scans_due_idx ON peak_scans (attempts, id) WHERE reason IS NULL AND worker IS NULL;
CREATE INDEX peak_scans_leased_idx ON peak_scans (lease_expires_at) WHERE worker IS NOT NULL;
