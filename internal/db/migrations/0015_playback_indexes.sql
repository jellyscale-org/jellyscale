-- Playbacks that may be live, by their last report, and each device's, for the
-- eight a device holds. A playback may also end 'replaced': a ninth Play on its
-- device ended it.
CREATE INDEX playbacks_live_idx ON playbacks (reported_at) WHERE ended_at IS NULL;
CREATE INDEX playbacks_device_idx ON playbacks (device_id) WHERE ended_at IS NULL;
