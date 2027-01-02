package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// A prepared rendition is a 1080p SDR or up-to-4K 10-bit HDR re-encode made ahead of any viewer for a films location
// whose operator asked for it (location.<name>.prepare), and played at Play from its stored segments in place of a
// re-encode made while the viewer waits (docs/engine/picture.md, "Prepared renditions"). It is an ordinary spec, with Prepared set: its
// segments are kept under its hash and generation, like every other, and its row in prepared_renditions says how
// far it is made and keeps it past the sweep's retention.
const (
	// preparedKeep is how long a rendition is kept from when it was made or a Play last selected it.
	preparedKeep = 30 * 24 * time.Hour
	// preparedAttempts is how many prepare jobs of one rendition may fail before it is not tried again: the hash
	// names the file's version, so a changed file is tried afresh.
	preparedAttempts = 3
	// preparedAudioBitrate is the stereo AAC a re-encode converts sound to (playback's convertedAudioBitrate).
	preparedAudioBitrate = 192_000
	// preparedStatTimeout bounds Play's store existence checks well below databaseWait
	// so a stalled store fails open without exhausting the request's DB context.
	preparedStatTimeout = time.Second
)

// PreparedSpec is the rendition a version's copy is prepared as for its default sound: its picture fitted into
// 1920x1080 at the H.264 level that takes it, mapped to SDR when it is HDR, with the sound as stereo AAC: as it is
// when it is already, converted when not. ok is false for a version
// that is no candidate: 1080 lines or fewer in standard range, a Dolby Vision picture with no base layer of its own
// (never re-encoded), or a length the reading did not measure from the packets. lengthTicks, from
// collection.PictureLength, is no part of the hash. Play asks for the same spec, so a rendition is found only for
// the version of the file it was made from.
func PreparedSpec(versionID string, found collection.Copy, lengthTicks int64, measured bool) (playback.Spec, bool) {
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	return PreparedSpecForAudio(versionID, found, lengthTicks, measured, source.DefaultAudio())
}

// PreparedSpecForAudio is PreparedSpec for the in-file audio track at audioIndex, which an explicit pick can select:
// its sound is stereo AAC, copied when the track already is and converted otherwise. A version with no such track
// is not offered a rendition.
func PreparedSpecForAudio(versionID string, found collection.Copy, lengthTicks int64, measured bool, audioIndex int) (playback.Spec, bool) {
	picture := found.Reading.Picture
	if picture == nil || !measured || lengthTicks <= 0 {
		return playback.Spec{}, false
	}
	if picture.HasNoBaseLayerDolbyVision() {
		return playback.Spec{}, false
	}
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	if audioIndex >= 0 && !preparedAudioTrack(found, audioIndex) {
		return playback.Spec{}, false
	}
	params := playback.Params{SourceID: source.ID, AudioIndex: audioIndex,
		VideoBitrate: playback.Unlimited - preparedAudioBitrate, AudioBitrate: preparedAudioBitrate}
	// The phones and browsers a 4K or HDR picture is re-encoded for take stereo AAC as it is, and Play copies such a
	// sound: so does the rendition, or no Play would select it. Any other sound is converted to stereo AAC.
	if track, ok := audioTrack(found, audioIndex); ok && track.Codec == "aac" && track.Channels <= 2 {
		params.AudioCodecs, params.MaxAudioChannels = []string{track.Codec}, track.Channels
	}
	made, err := playback.NewSpec(compact(versionID), params, source)
	if err != nil || made.ToneMap == "" && picture.Height <= playback.MaxHeight && !picture.UltraHD() {
		return playback.Spec{}, false
	}
	width, height := playback.Fitted(picture.Width, picture.Height, picture.SampleAspectRatio, 0, 0)
	level, ok := playback.LevelFor(width, height, playback.FrameRateOf(picture.Stream()), int64(width)*int64(height)*6)
	if !ok {
		return playback.Spec{}, false
	}
	made = made.Framed(width, height, level, picture.Codec)
	made.LengthMs, made.Prepared = lengthTicks/10_000, true
	return made, true
}

// PreparedHDRSpec is the 10-bit HDR prepared rendition a version's copy is
// prepared as for its default sound in videoCodec ("av1" or "hevc"), capped at
// the film's own resolution and at most 3840x2160. SDR sources (including
// 10-bit BT.709 SDR) and Dolby Vision with compatibility 0 are never prepared
// as HDR.
func PreparedHDRSpec(versionID string, found collection.Copy, lengthTicks int64, measured bool, videoCodec string) (playback.Spec, bool) {
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	return PreparedHDRSpecForAudio(versionID, found, lengthTicks, measured, source.DefaultAudio(), videoCodec)
}

// PreparedHDRSpecForAudio is PreparedHDRSpec for the in-file audio track at
// audioIndex, with stereo AAC sound (copied when already stereo AAC, converted
// otherwise).
func PreparedHDRSpecForAudio(versionID string, found collection.Copy, lengthTicks int64, measured bool, audioIndex int, videoCodec string) (playback.Spec, bool) {
	picture := found.Reading.Picture
	if picture == nil || !measured || lengthTicks <= 0 {
		return playback.Spec{}, false
	}
	if videoCodec != "hevc" && videoCodec != "av1" {
		return playback.Spec{}, false
	}
	if picture.HasNoBaseLayerDolbyVision() {
		return playback.Spec{}, false
	}
	transfer := (playback.Source{Streams: []playback.Stream{picture.Stream()}}).ToneMap()
	if transfer != playback.PQ && transfer != playback.HLG {
		return playback.Spec{}, false
	}
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	if audioIndex >= 0 && !preparedAudioTrack(found, audioIndex) {
		return playback.Spec{}, false
	}
	params := playback.Params{SourceID: source.ID, AudioIndex: audioIndex,
		VideoBitrate: playback.Unlimited - preparedAudioBitrate, AudioBitrate: preparedAudioBitrate}
	if track, ok := audioTrack(found, audioIndex); ok && track.Codec == "aac" && track.Channels <= 2 {
		params.AudioCodecs, params.MaxAudioChannels = []string{track.Codec}, track.Channels
	}
	made, err := playback.NewSpec(compact(versionID), params, source)
	if err != nil {
		return playback.Spec{}, false
	}
	width, height := playback.FittedFor(videoCodec, picture.Width, picture.Height, picture.SampleAspectRatio, 0, 0)
	if width < 2 || height < 2 {
		return playback.Spec{}, false
	}
	fps := playback.FrameRateOf(picture.Stream())
	bitrate := int64(width) * int64(height) * playback.HDRBitsPerPixel
	var level int
	var ok bool
	if videoCodec == "hevc" {
		level, ok = playback.HEVCLevelFor(width, height, fps, bitrate)
	} else {
		level, ok = playback.AV1LevelFor(width, height, fps, bitrate)
	}
	if !ok {
		return playback.Spec{}, false
	}
	made = made.FramedHDR(width, height, level, picture.Codec, videoCodec, transfer)
	made.LengthMs, made.Prepared = lengthTicks/10_000, true
	return made, true
}

// PreparedVideoSpec is the separate video-only 1080p SDR rendition a version's
// copy is prepared as so one prepared video rendition is reused across audio
// tracks without duplicating full combined inventories. Its hash matches the
// video-only spec emitted by separate-audio HLS playback.
func PreparedVideoSpec(versionID string, found collection.Copy, lengthTicks int64, measured bool) (playback.Spec, bool) {
	picture := found.Reading.Picture
	if picture == nil || !measured || lengthTicks <= 0 {
		return playback.Spec{}, false
	}
	if picture.HasNoBaseLayerDolbyVision() {
		return playback.Spec{}, false
	}
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	params := playback.Params{SourceID: source.ID, AudioIndex: -1,
		VideoBitrate: playback.Unlimited - preparedAudioBitrate, AudioBitrate: 0}
	made, err := playback.NewSpec(compact(versionID), params, source)
	if err != nil || made.ToneMap == "" && picture.Height <= playback.MaxHeight && !picture.UltraHD() {
		return playback.Spec{}, false
	}
	width, height := playback.Fitted(picture.Width, picture.Height, picture.SampleAspectRatio, 0, 0)
	level, ok := playback.LevelFor(width, height, playback.FrameRateOf(picture.Stream()), int64(width)*int64(height)*6)
	if !ok {
		return playback.Spec{}, false
	}
	made = made.Framed(width, height, level, picture.Codec)
	made.LengthMs, made.Prepared = lengthTicks/10_000, true
	return made, true
}

// PreparedAudioSpecForTrack is the independent audio-only rendition paired with
// a 1080p prepared video-only rendition for the in-file audio track at
// audioIndex: stereo AAC, copied when the track is already stereo AAC and
// safely aligned to the picture start, and encoded otherwise.
func PreparedAudioSpecForTrack(versionID string, found collection.Copy, lengthTicks int64, measured bool, audioIndex int) (playback.Spec, bool) {
	picture := found.Reading.Picture
	if picture == nil || !measured || lengthTicks <= 0 || audioIndex < 0 {
		return playback.Spec{}, false
	}
	if picture.HasNoBaseLayerDolbyVision() {
		return playback.Spec{}, false
	}
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	if source.ToneMap() == "" && picture.Height <= playback.MaxHeight {
		return playback.Spec{}, false
	}
	track, ok := audioTrack(found, audioIndex)
	if !ok {
		return playback.Spec{}, false
	}
	lengthMs := lengthTicks / 10_000
	ap := playback.AudioParams{
		SourceID:   source.ID,
		AudioIndex: audioIndex,
		LengthMs:   lengthMs,
	}
	if track.Codec == "aac" && track.Channels <= 2 && track.StartTicks != nil &&
		playback.AudioCopyAligned(float64(*track.StartTicks)/1e7, float64(found.PictureStartMs)/1e3, track.Codec, track.SampleRate) {
		ap.AudioCodecs, ap.MaxAudioChannels = []string{track.Codec}, track.Channels
	} else {
		ap.AudioEncode = "aac"
		ap.AudioChannels = 2
		ap.AudioBitrate = preparedAudioBitrate
	}
	made, err := playback.NewAudioSpec(compact(versionID), ap, source)
	if err != nil {
		return playback.Spec{}, false
	}
	return made, true
}

// EnsurePreparedAudioForLanguage inserts a prepared_renditions row for the
// matching non-default, non-original, non-special audio track of a 1080p SDR
// prepared candidate when budget has room for it. It never clears an evicted
// tombstone, never duplicates an existing row, and never queues a job directly;
// the idle preparer picks it up at lowest priority.
func EnsurePreparedAudioForLanguage(ctx context.Context, pool *pgxpool.Pool, budget int64, versionID string, found collection.Copy, lengthTicks int64, measured bool, audioIndex int) (bool, error) {
	if pool == nil || budget <= 0 || audioIndex < 0 {
		return false, nil
	}
	if _, ok := PreparedVideoSpec(versionID, found, lengthTicks, measured); !ok || !found.Reading.Picture.UltraHD() {
		return false, nil
	}
	if slices.Contains(preparedDefaultAudioIndexes(found), audioIndex) {
		return false, nil
	}
	made, ok := PreparedAudioSpecForTrack(versionID, found, lengthTicks, measured, audioIndex)
	if !ok {
		return false, nil
	}
	layout := playback.EncodedLayout(made.LengthMs * 10_000)
	segments := layout.Count()
	if segments <= 0 {
		return false, nil
	}
	fits, _, err := RoomForPrepared(ctx, pool, budget, made, true)
	if err != nil || !fits {
		return false, err
	}
	hash := made.Hash()
	var inserted bool
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))", hash); err != nil {
			return err
		}
		fitsTx, _, err := RoomForPrepared(ctx, tx, budget, made, true)
		if err != nil || !fitsTx {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments)
			VALUES ($1, $2, `+currentGeneration("$1")+`, $3)
			ON CONFLICT (spec_hash) DO NOTHING`,
			hash, made.Source, segments)
		if err != nil {
			return err
		}
		inserted = tag.RowsAffected() > 0
		return nil
	})
	return inserted, err
}

// preparedDefaultAudioIndexes are the audio tracks proactively prepared as
// independent audio-only renditions beside a 1080p video-only rendition: the
// default track, plus the first non-special track explicitly marked original
// when it differs from the default.
func preparedDefaultAudioIndexes(found collection.Copy) []int {
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	var indexes []int
	if def := source.DefaultAudio(); def >= 0 && preparedAudioTrack(found, def) {
		indexes = append(indexes, def)
	}
	for _, track := range found.Reading.Tracks {
		if track.Kind != "audio" || track.Original == nil || !*track.Original {
			continue
		}
		comm, ad := media.TitleFlags(track.Title)
		if track.Commentary || track.AudioDescription || comm || ad {
			continue
		}
		if !slices.Contains(indexes, track.Index) {
			indexes = append(indexes, track.Index)
		}
		break
	}
	return indexes
}

// preparedAudioIndexes are the in-file audio tracks whose renditions the preparer makes for a copy: its default
// sound, then every other audio track in file order. An explicit pick of any of them can then select its rendition.
func preparedAudioIndexes(found collection.Copy) []int {
	source := playback.Source{ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
		Streams: found.Reading.Streams()}
	indexes := []int{source.DefaultAudio()}
	for _, track := range found.Reading.Tracks {
		if track.Kind == "audio" && !slices.Contains(indexes, track.Index) {
			indexes = append(indexes, track.Index)
		}
	}
	return indexes
}

func preparedAudioTrack(found collection.Copy, audioIndex int) bool {
	_, ok := audioTrack(found, audioIndex)
	return ok
}

func audioTrack(found collection.Copy, audioIndex int) (media.Track, bool) {
	for _, track := range found.Reading.Tracks {
		if track.Index == audioIndex && track.Kind == "audio" {
			return track, true
		}
	}
	return media.Track{}, false
}

func compact(id string) string { return strings.ReplaceAll(strings.ToLower(id), "-", "") }

// SelectPreparedIn checks inside tx whether the rendition of hash is made whole
// in its current generation, refreshing kept_at under the spec's shared lock so
// a concurrent sweep cannot evict it before the playback commits.
func SelectPreparedIn(ctx context.Context, tx pgx.Tx, hash string) (bool, error) {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))", hash); err != nil {
		return false, err
	}
	kept := false
	err := tx.QueryRow(ctx, `UPDATE prepared_renditions SET kept_at = now()
		WHERE spec_hash = $1 AND ready_at IS NOT NULL AND evicted_at IS NULL AND generation = `+currentGeneration("$1")+` RETURNING true`, hash).Scan(&kept)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return kept, err
}

// DemandPreparedIn clears a 30-day expiry or budget-eviction tombstone inside
// tx on genuine Play demand so the preparer remakes the rendition on an idle
// pass, leaving non-evicted rows untouched.
func DemandPreparedIn(ctx context.Context, tx pgx.Tx, hash string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))", hash); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE prepared_renditions
		SET evicted_at = NULL, kept_at = now(), attempts = 0, error = NULL
		WHERE spec_hash = $1 AND evicted_at IS NOT NULL`, hash)
	if err == nil && tag.RowsAffected() > 0 {
		preparedOutcomes.WithLabelValues("regenerated").Inc()
	}
	return err
}

// PreparedWhole says whether the rendition of the hash is still made whole in its spec's current generation: false
// once the sweep has removed it, when what a viewer plays of it is made again while it waits.
func PreparedWhole(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string) (bool, error) {
	var whole bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL
		AND evicted_at IS NULL AND generation = `+currentGeneration("$1")+`)`, hash).Scan(&whole)
	return whole, err
}

// resetLostPrepared moves a ready (or, when allowPartial is set, an
// in_progress row with made > 0) prepared rendition whose stored objects in
// expectedGen are confirmed missing out of ready and onto the next generation,
// clearing finished-job coverage so the preparer makes it again without
// manual database edits. It keeps kept_at intact and leaves evicted_at NULL so
// both bulk (1080p) and demand-driven (4k-hdr) renditions are picked up on the
// next prepare pass. When listBegan is non-zero, a ready row with
// ready_at >= listBegan is never touched (it completed after the listing began).
// It returns false without modifying anything if the generation already moved
// on, the row is no longer eligible or is a gone file version
// (kept_at = '-infinity'), or a job for the spec is live.
func resetLostPrepared(ctx context.Context, pool *pgxpool.Pool, hash string, expectedGen int, hasObjects bool, listBegan time.Time, allowPartial bool) (newGen int, reset bool, err error) {
	var began *time.Time
	if !listBegan.IsZero() {
		t := listBegan
		began = &t
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", hash); err != nil {
			return err
		}
		var gen int
		if err := tx.QueryRow(ctx, "SELECT "+currentGeneration("$1"), hash).Scan(&gen); err != nil {
			return err
		}
		if gen != expectedGen {
			return nil
		}
		var eligible bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM prepared_renditions
				WHERE spec_hash = $1 AND generation = $2
					AND evicted_at IS NULL AND kept_at > '-infinity'
					AND ((ready_at IS NOT NULL AND ($3::timestamptz IS NULL OR ready_at < $3))
						OR ($4 AND ready_at IS NULL AND made > 0)))
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs
				WHERE spec_hash = $1 AND state IN ('queued', 'running'))`,
			hash, expectedGen, began, allowPartial).Scan(&eligible); err != nil || !eligible {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)
			ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1,
				slow_workers = '{}', slow_cause = '', slow_at = NULL
			RETURNING generation`, hash).Scan(&newGen); err != nil {
			return err
		}
		if hasObjects {
			if _, err := tx.Exec(ctx, "INSERT INTO sweep_evictions (spec_hash, generation) VALUES ($1, $2) ON CONFLICT DO NOTHING", hash, expectedGen); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE transcode_jobs SET next_segment = start_segment
			WHERE spec_hash = $1 AND state NOT IN ('queued', 'running') AND next_segment > start_segment`, hash); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE prepared_renditions
			SET generation = $2, made = 0, ready_at = NULL, evicted_at = NULL, attempts = 0, error = NULL
			WHERE spec_hash = $1 AND generation = $3 AND evicted_at IS NULL AND kept_at > '-infinity'`,
			hash, newGen, expectedGen); err != nil {
			return err
		}
		reset = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	if reset {
		preparedOutcomes.WithLabelValues("regenerated").Inc()
	}
	return newGen, reset, nil
}

// CheckPrepared checks in a single query whether a prepared rendition is ready
// in its current generation, and when Segments is wired verifies its init and
// first segment concurrently under a tight timeout. Only confirmed
// store.ErrNotFound (or a zero-byte object) clears the stale ready row and
// returns false so Play falls back to live/on-demand playback and the preparer
// can remake it. Any transient store error or timeout fails open, leaving the
// healthy ready row untouched and returning true.
func (j *Jobs) CheckPrepared(ctx context.Context, hash string) (bool, error) {
	if j == nil || j.Pool == nil {
		return false, nil
	}
	var gen int
	err := j.Pool.QueryRow(ctx, `SELECT generation FROM prepared_renditions
		WHERE spec_hash = $1 AND ready_at IS NOT NULL AND evicted_at IS NULL AND kept_at > '-infinity'
			AND generation = `+currentGeneration("$1"), hash).Scan(&gen)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if j.Segments == nil {
		return true, nil
	}
	statCtx, cancel := context.WithTimeout(ctx, preparedStatTimeout)
	defer cancel()
	type statResult struct {
		key     string
		missing bool
		err     error
	}
	results := make(chan statResult, 2)
	for _, n := range []int{-1, 0} {
		key := pieceKey(hash, gen, n)
		go func() {
			obj, statErr := j.Segments.Stat(statCtx, key)
			if statErr == nil && obj.Size == 0 {
				results <- statResult{key: key, missing: true}
				return
			}
			results <- statResult{key: key, missing: errors.Is(statErr, store.ErrNotFound), err: statErr}
		}()
	}
	var missingKey, transientKey string
	var transientErr error
	for range 2 {
		res := <-results
		if res.missing && missingKey == "" {
			missingKey = res.key
		} else if res.err != nil && !res.missing && transientErr == nil {
			transientErr, transientKey = res.err, res.key
		}
	}
	if missingKey == "" {
		if transientErr != nil {
			j.log().Warn("checking a ready prepared rendition in the store failed; leaving it as ready",
				"spec", hash, "generation", gen, "key", transientKey, "error", transientErr)
		}
		return true, nil
	}
	if nextGen, reset, resetErr := resetLostPrepared(ctx, j.Pool, hash, gen, true, time.Time{}, false); resetErr != nil {
		j.log().Warn("clearing a ready prepared rendition with missing segments failed",
			"spec", hash, "generation", gen, "missing_key", missingKey, "error", resetErr)
	} else if reset {
		j.log().Warn("a ready prepared rendition is missing stored segments; clearing it so it can be made again",
			"spec", hash, "generation", gen, "next_generation", nextGen, "missing_key", missingKey)
	}
	return false, nil
}

// ConfirmAndResetLostPrepared checks, when a segment request hits
// store.ErrNotFound for a prepared spec, whether the spec is still marked ready
// in generation and Stat confirms the object is truly missing (not a transient
// read error). When confirmed, it clears the ready row and returns the new
// generation.
func (j *Jobs) ConfirmAndResetLostPrepared(ctx context.Context, hash string, generation, n int) (int, bool) {
	if j == nil || j.Segments == nil {
		return 0, false
	}
	var ready bool
	err := j.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM prepared_renditions
		WHERE spec_hash = $1 AND generation = $2 AND ready_at IS NOT NULL
			AND evicted_at IS NULL AND kept_at > '-infinity'
			AND generation = `+currentGeneration("$1")+`)`, hash, generation).Scan(&ready)
	if err != nil || !ready {
		return 0, false
	}
	key := pieceKey(hash, generation, n)
	obj, err := j.Segments.Stat(ctx, key)
	if err == nil && obj.Size > 0 {
		return 0, false
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, false
	}
	nextGen, reset, resetErr := resetLostPrepared(ctx, j.Pool, hash, generation, true, time.Time{}, false)
	if resetErr != nil {
		j.log().Warn("clearing a ready prepared rendition with a missing segment failed",
			"spec", hash, "generation", generation, "missing_key", key, "error", resetErr)
		return 0, false
	}
	if reset {
		j.log().Warn("a ready prepared rendition is missing a stored segment; clearing it so it can be made again",
			"spec", hash, "generation", generation, "next_generation", nextGen, "missing_key", key)
		return nextGen, true
	}
	return 0, false
}

// preparedCeiling is the conservative size a rendition may occupy: its declared bitrate over its whole length.
func preparedCeiling(made playback.Spec) int64 {
	if made.AudioOnly {
		return made.SoundBitrate() / 8 * made.LengthMs / 1000
	}
	return (made.VideoBitrate + made.AudioBitrate) / 8 * made.LengthMs / 1000
}

// RoomForPrepared says whether the made store can hold one more rendition of made at its bitrate ceiling beside what
// it holds now. When a partial rendition of made already has segments recorded in the current generation, its own
// already-made fraction is subtracted from the remaining ceiling so a preempted partial rendition can resume instead of
// stalling budget_full against bytes it already occupies in sweeps.store_bytes, while a rendition whose full ceiling
// exceeds budget never fits. held is the bytes counted, for the operator's log.
//
// A permanent rendition counts only what the permanent ones hold, up to their share of the budget: the sweep removes
// everything else that nobody is watching to make way for it.
func RoomForPrepared(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, budget int64, made playback.Spec, permanent bool) (fits bool, held int64, err error) {
	if budget <= 0 {
		return false, 0, nil
	}
	counted := "segments"
	if permanent {
		counted, budget = "permanent", permanentLimit(budget)
	}
	var madeSegs, totalSegs int
	if err := q.QueryRow(ctx, `SELECT
		COALESCE((SELECT store_bytes FROM sweeps WHERE name = $2), 0),
		COALESCE((SELECT made FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NULL AND ready_at IS NULL AND generation = `+currentGeneration("$1")+`), 0),
		COALESCE((SELECT segments FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NULL AND ready_at IS NULL AND generation = `+currentGeneration("$1")+`), 0)`,
		made.Hash(), counted).Scan(&held, &madeSegs, &totalSegs); err != nil {
		return false, 0, err
	}
	ceiling := preparedCeiling(made)
	if ceiling > budget {
		return false, held, nil
	}
	remaining := ceiling
	if madeSegs > 0 && totalSegs > 0 {
		if madeSegs >= totalSegs {
			remaining = 0
		} else {
			remaining = ceiling * int64(totalSegs-madeSegs) / int64(totalSegs)
		}
	}
	return held+remaining <= budget, held, nil
}

// TrackPrepared records that Play is making this rendition on demand. It starts or refreshes an unready row's keep so
// partial work is not aged out while watched, clears a budget or expiry tombstone on genuine demand, and leaves a whole
// rendition of the current generation alone. A changed file has another hash and another row.
func TrackPrepared(ctx context.Context, conn execer, hash, source string, segments int) error {
	_, err := conn.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, kept_at)
		VALUES ($1, $2, `+currentGeneration("$1")+`, $3, now())
		ON CONFLICT (spec_hash) DO UPDATE SET
			kept_at = now(),
			segments = EXCLUDED.segments,
			generation = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN EXCLUDED.generation ELSE prepared_renditions.generation END,
			made = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN 0 ELSE prepared_renditions.made END,
			ready_at = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN NULL ELSE prepared_renditions.ready_at END,
			evicted_at = NULL,
			attempts = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN 0 ELSE prepared_renditions.attempts END,
			error = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN NULL ELSE prepared_renditions.error END
		WHERE prepared_renditions.ready_at IS NULL OR prepared_renditions.generation <> EXCLUDED.generation`,
		hash, source, segments)
	return err
}

// promotePrepared marks a whole rendition made during Play ready after its job completes successfully, under the
// spec's lock so a sweep cannot evict it in between the check and the write. Only the job's own current generation
// counts, and only the contiguous stored run from segment 0 to the film's end of successfully completed jobs in that
// generation: a resume that reaches the end is partial on its own, a failed, cancelled or still-running job has no
// complete run, and an ordinary conversion never has Prepared set. The row it writes is a normal prepared row, so the
// 30-day keep, budget eviction and Play selection all apply unchanged.
func promotePrepared(ctx context.Context, pool *pgxpool.Pool, job claimed, segments int) error {
	if !job.Spec.Prepared {
		return nil
	}
	promoted := false
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", job.Hash); err != nil {
			return err
		}
		var generation int
		if err := tx.QueryRow(ctx, "SELECT "+currentGeneration("$1"), job.Hash).Scan(&generation); err != nil {
			return err
		}
		if job.Generation != generation {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT start_segment, next_segment FROM transcode_jobs
			WHERE spec_hash = $1 AND generation = $2 AND state = 'done' AND next_segment > start_segment`, job.Hash, generation)
		if err != nil {
			return err
		}
		type piece struct{ start, next int }
		var pieces []piece
		for rows.Next() {
			var at piece
			if err := rows.Scan(&at.start, &at.next); err != nil {
				rows.Close()
				return err
			}
			pieces = append(pieces, at)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		end := 0
		for {
			extended := false
			for _, at := range pieces {
				if at.start <= end && end < at.next {
					end = at.next
					extended = true
				}
			}
			if !extended {
				break
			}
		}
		if end < segments {
			return nil
		}
		_, err = tx.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, $3, $4, $4, now(), now())
			ON CONFLICT (spec_hash) DO UPDATE SET
				segments = EXCLUDED.segments,
				generation = EXCLUDED.generation,
				made = EXCLUDED.made,
				ready_at = now(),
				kept_at = now(),
				evicted_at = NULL,
				attempts = 0,
				error = NULL`, job.Hash, job.Spec.Source, generation, segments)
		if err == nil {
			promoted = true
		}
		return err
	})
	if err == nil && promoted {
		preparedOutcomes.WithLabelValues("ready").Inc()
	}
	return err
}

// recordPrepared moves the rendition on past segment n, which the job has stored and recorded, and marks it made
// whole at its last segment. Only the next segment after those made without a gap counts.
func recordPrepared(ctx context.Context, pool *pgxpool.Pool, job claimed, n int) error {
	var ready bool
	err := pool.QueryRow(ctx, `UPDATE prepared_renditions SET made = $3 + 1,
			ready_at = CASE WHEN $3 + 1 >= segments THEN now() END,
			kept_at = CASE WHEN $3 + 1 >= segments THEN now() ELSE kept_at END
		WHERE spec_hash = $1 AND generation = $2 AND made = $3 AND evicted_at IS NULL
		RETURNING ready_at IS NOT NULL`, job.Hash, job.Generation, n).Scan(&ready)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && ready {
		preparedOutcomes.WithLabelValues("ready").Inc()
	}
	return err
}

// preparationFailed counts a failed prepare job against its rendition. A rendition that failed preparedAttempts
// times is not prepared again until its file changes.
func (w *Worker) preparationFailed(ctx context.Context, job claimed, reason string, log *slog.Logger) {
	var attempts int
	err := w.Pool.QueryRow(ctx, `UPDATE prepared_renditions SET attempts = attempts + 1, error = NULLIF($2, '')
		WHERE spec_hash = $1 AND generation = $3 RETURNING attempts`, job.Hash, reason, job.Generation).Scan(&attempts)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Error("counting a failed preparation failed", "error", err)
		return
	}
	preparedOutcomes.WithLabelValues("failed").Inc()
	log.Warn("preparing a rendition failed; it is tried again on a later pass, until it has failed three times for this version of the file",
		"kind", preparedKind(job.Spec), "attempts", attempts, "why", reason)
}

func preparedKind(made playback.Spec) string {
	switch {
	case made.AudioOnly:
		return "audio"
	case made.HDRReencode():
		return "4k-hdr"
	default:
		return "1080p"
	}
}

func prepareLocations(sdr, hdr []string) []string {
	locations := make([]string, 0, len(sdr)+len(hdr))
	for _, loc := range sdr {
		if !slices.Contains(locations, loc) {
			locations = append(locations, loc)
		}
	}
	for _, loc := range hdr {
		if !slices.Contains(locations, loc) {
			locations = append(locations, loc)
		}
	}
	return locations
}

// lowest runs a prepared rendition's ffmpeg at the lowest priority, as mediatool's Background does, so that it takes
// only the cores the viewers' jobs beside it leave. nice execs ffmpeg in its own process, so the process is ffmpeg's,
// and every thread ffmpeg starts has its priority. It says whether nice was found.
func lowest(cmd *exec.Cmd) bool {
	nice, err := exec.LookPath("nice")
	if err != nil {
		return false
	}
	cmd.Args = append([]string{"nice", "-n", "19", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = nice
	return true
}

// away says that the films location does not answer, or lists nothing.
func (w *Worker) away(ctx context.Context, location string) bool {
	films, err := w.Media(location)
	checked, ok := films.(collection.Files)
	return err != nil || ok && !collection.Answers(ctx, checked)
}

// prepare is one pass of the preparer, which one worker a sweep period runs: it lets go of the renditions of file
// versions that are gone from these copies, and queues the next rendition to make, if a worker has room for it and
// the made location's budget has room for all of it. It queues one at a time, and nothing while one waits for a
// worker, so the queue is never the preparer's.
func (w *Worker) prepare(ctx context.Context) error { return w.prepareAt(ctx, "") }

// prepareAt is prepare, queueing only a copy of a film at the location when one
// is named. The sweep and a subtitle claim may run it at once.
func (w *Worker) prepareAt(ctx context.Context, only string) error {
	w.preparing.Lock()
	defer w.preparing.Unlock()
	if err := w.releaseCopies(ctx); err != nil {
		return err
	}
	// Nothing new is queued for a location that does not answer, or lists nothing.
	locations := slices.DeleteFunc(prepareLocations(w.Prepare, w.PrepareHDR), func(location string) bool { return w.away(ctx, location) })
	if len(locations) == 0 {
		return nil
	}
	copies, err := collection.CopiesIn(ctx, w.Pool, locations)
	if err != nil {
		return err
	}
	type candidate struct {
		found      collection.KeptCopy
		hash       string
		audioIndex int
		hdrCodec   string // "" for 1080p SDR, or a codec from spec.HDRCodecs()
		separate   bool   // video-only 1080p rendition (audioIndex == -1) or independent audio-only rendition
		audioOnly  bool
	}
	var candidates []candidate
	var wanted []wantedCopy
	// Never nil: ANY of a NULL array matches nothing, and the renditions of copies with no candidate left would stay.
	// validHashes includes every current-file prepared spec kind (separate video-only, independent audio-only,
	// on-demand combined 1080p, and on-demand 4k-hdr) so existing combined renditions keep playing and expire
	// naturally without mass invalidation, while a changed file's old hashes drop out at once.
	dueHashes, dueBulk, validHashes, sources := []string{}, []bool{}, []string{}, []string{}
	type copyLength struct {
		length   int64
		measured bool
	}
	lengths := make(map[string]copyLength, len(copies))
	for _, found := range copies {
		_, length, measured, _, err := collection.PictureLength(ctx, w.Pool, found.VersionID, found.Reading.Picture, found.LengthMs)
		if err != nil {
			return err
		}
		lengths[found.ID] = copyLength{length: length, measured: measured}
	}
	for _, found := range copies {
		sources = append(sources, compact(found.ID))
		// Only a 4K file has its 1080p copy made ahead; others' rows stay valid until they expire.
		wantSDR := slices.Contains(w.Prepare, found.Location) && found.Reading.Picture != nil && found.Reading.Picture.UltraHD()
		wantHDR := slices.Contains(w.PrepareHDR, found.Location)
		cl := lengths[found.ID]
		length, measured := cl.length, cl.measured
		// Prefer preparing one separate video-only 1080p SDR rendition plus the
		// default (and marked original, when different) audio-only rendition(s)
		// instead of duplicating full combined video+audio inventories across
		// audio tracks. Audio-only hashes include the regular segment layout, so
		// use the copy's measured picture length.
		if made, ok := PreparedVideoSpec(found.VersionID, found.Copy, length, measured); ok {
			h := made.Hash()
			validHashes = append(validHashes, h)
			if wantSDR {
				candidates = append(candidates, candidate{found: found, hash: h, audioIndex: -1, separate: true})
				wanted = append(wanted, wantedCopy{found.ID, h, preparedCeiling(made)})
				dueHashes = append(dueHashes, h)
				dueBulk = append(dueBulk, true)
			}
		}
		defaultAudio := preparedDefaultAudioIndexes(found.Copy)
		// Queue proactive default/original audio-only renditions before non-bulk
		// resumptions of combined or non-default audio rows.
		for _, audioIndex := range defaultAudio {
			if made, ok := PreparedAudioSpecForTrack(found.VersionID, found.Copy, length, measured, audioIndex); ok {
				h := made.Hash()
				validHashes = append(validHashes, h)
				if wantSDR {
					candidates = append(candidates, candidate{found: found, hash: h, audioIndex: audioIndex, separate: true, audioOnly: true})
					dueHashes = append(dueHashes, h)
					dueBulk = append(dueBulk, true)
					wanted = append(wanted, wantedCopy{found.ID, h, preparedCeiling(made)})
				}
			}
		}
		for _, audioIndex := range preparedAudioIndexes(found.Copy) {
			if audioIndex >= 0 && !slices.Contains(defaultAudio, audioIndex) {
				if made, ok := PreparedAudioSpecForTrack(found.VersionID, found.Copy, length, measured, audioIndex); ok {
					h := made.Hash()
					validHashes = append(validHashes, h)
					if wantSDR {
						candidates = append(candidates, candidate{found: found, hash: h, audioIndex: audioIndex, separate: true, audioOnly: true})
						dueHashes = append(dueHashes, h)
						dueBulk = append(dueBulk, false)
					}
				}
			}
			// Keep existing or on-demand combined 1080p renditions valid and
			// resumable without proactively duplicating combined inventories.
			if made, ok := PreparedSpecForAudio(found.VersionID, found.Copy, length, measured, audioIndex); ok {
				h := made.Hash()
				validHashes = append(validHashes, h)
				if wantSDR {
					candidates = append(candidates, candidate{found: found, hash: h, audioIndex: audioIndex})
					dueHashes = append(dueHashes, h)
					dueBulk = append(dueBulk, false)
				}
			}
			for _, codec := range playback.HDRCodecs() {
				if made, ok := PreparedHDRSpecForAudio(found.VersionID, found.Copy, length, measured, audioIndex, codec); ok {
					h := made.Hash()
					validHashes = append(validHashes, h)
					if wantHDR {
						candidates = append(candidates, candidate{found: found, hash: h, audioIndex: audioIndex, hdrCodec: codec})
						dueHashes = append(dueHashes, h)
						dueBulk = append(dueBulk, false)
					}
				}
			}
		}
	}
	// A rendition of a file's earlier version is never selected again: drop any evicted tombstone at once and let the
	// sweep remove any remaining segments and row.
	if _, err := w.Pool.Exec(ctx, `DELETE FROM prepared_renditions
		WHERE source_id = ANY($1) AND NOT spec_hash = ANY($2) AND evicted_at IS NOT NULL`, sources, validHashes); err != nil {
		return err
	}
	if _, err := w.Pool.Exec(ctx, `UPDATE prepared_renditions SET kept_at = '-infinity', permanent = false
		WHERE source_id = ANY($1) AND NOT spec_hash = ANY($2) AND evicted_at IS NULL AND kept_at > '-infinity'`, sources, validHashes); err != nil {
		return err
	}
	var copies1080, unasked []string
	for i, each := range candidates {
		if each.hdrCodec == "" {
			copies1080 = append(copies1080, each.hash)
			if dueBulk[i] {
				unasked = append(unasked, each.hash)
			}
		}
	}
	if err := w.markPermanent(ctx, copies1080, unasked); err != nil {
		return err
	}
	if err := w.reportCopies(ctx, wanted); err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	if w.Budget <= 0 {
		w.Log.Warn("prepared rendition generation is paused: made.budget is not set", "locations", locations)
		return nil
	}
	// Bulk targets ("1080p") proactively queue separate video-only and default
	// audio-only renditions (p.spec_hash IS NULL) alongside interrupted or
	// stale-generation rows. Combined 1080p renditions and demand-driven
	// targets ("4k-hdr") never queue speculative copies with no viewer demand;
	// they complete or refresh only renditions that already have a
	// prepared_renditions row.
	// Prioritize existing unready, interrupted, generation-rolled, or re-demanded
	// rows ahead of fresh unwatched bulk films, keeping discovery order among ties.
	rows, err := w.Pool.Query(ctx, `SELECT h.hash FROM unnest($1::text[], $2::boolean[]) WITH ORDINALITY AS h(hash, bulk, at)
		LEFT JOIN prepared_renditions p ON p.spec_hash = h.hash
		WHERE ((h.bulk AND p.spec_hash IS NULL)
				OR (p.spec_hash IS NOT NULL AND p.evicted_at IS NULL AND (p.generation <> `+currentGeneration("h.hash")+`
					OR (p.ready_at IS NULL AND p.attempts < $3))))
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = h.hash AND `+live("j")+`)
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs q WHERE q.prepare AND q.state = 'queued' AND `+live("q")+`)
			-- A copy the made store did not take counted no attempt, so this is all that keeps the next from being
			-- made at once.
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs f WHERE f.prepare AND f.state = 'failed' AND f.slow_cause = 'store'
				AND f.ended_at > now() - interval '1 minute')
		ORDER BY (p.spec_hash IS NOT NULL) DESC, h.at`, dueHashes, dueBulk, preparedAttempts)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	short := only != ""       // a rendition of this pass has no room; only the sweep's own pass says so
	busy := map[string]bool{} // locations whose read turn is taken
	for i, hash := range due {
		at := slices.IndexFunc(candidates, func(each candidate) bool { return each.hash == hash })
		cand := candidates[at]
		found := cand.found
		if busy[found.Location] || only != "" && found.Location != only {
			continue
		}
		cachedLen := lengths[found.ID]
		length, measured := cachedLen.length, cachedLen.measured
		var made playback.Spec
		var ok bool
		switch {
		case cand.hdrCodec != "":
			made, ok = PreparedHDRSpecForAudio(found.VersionID, found.Copy, length, measured, cand.audioIndex, cand.hdrCodec)
		case cand.separate && cand.audioOnly:
			made, ok = PreparedAudioSpecForTrack(found.VersionID, found.Copy, length, measured, cand.audioIndex)
		case cand.separate:
			made, ok = PreparedVideoSpec(found.VersionID, found.Copy, length, measured)
		default:
			made, ok = PreparedSpecForAudio(found.VersionID, found.Copy, length, measured, cand.audioIndex)
		}
		if !ok {
			continue
		}
		outcome, err := w.queuePrepared(ctx, made, found.Location, cand.hdrCodec == "", len(due)-i-1, short || hash == w.shortOfRoom)
		if err != nil {
			return err
		}
		if outcome != prepareNoRoom && hash == w.shortOfRoom {
			w.shortOfRoom = "" // it had room, so its being short again is news
		}
		switch outcome {
		case prepareSkipped:
			continue
		case prepareBusy: // it stays due, and one elsewhere need not wait
			busy[found.Location] = true
			continue
		case prepareNoRoom: // it stays due, and a smaller one behind it may fit
			if !short {
				short, w.shortOfRoom = true, hash
			}
			continue
		}
		return nil // queued, or no worker is idle
	}
	return nil
}

type prepareOutcome int

const (
	prepareWait prepareOutcome = iota
	prepareQueued
	prepareSkipped
	prepareNoRoom
	prepareBusy
)

// queuePrepared queues a prepare job of the rendition at the first segment it lacks, when an idle worker has room for
// it and the made location's budget has room for the whole rendition at its bitrate ceiling (beside what it holds now),
// so that preparing never fills the store only to have the budget remove what was prepared. A lack of room that was
// already said is not said or counted again. A copy from a location with a read limit takes its turn at that limit.
func (w *Worker) queuePrepared(ctx context.Context, made playback.Spec, location string, permanent bool, behind int, said bool) (prepareOutcome, error) {
	if w.Budget <= 0 {
		return prepareWait, nil
	}
	hash := made.Hash()
	layout := playback.EncodedLayout(made.LengthMs * 10_000)
	segments := layout.Count()
	fits, held, err := RoomForPrepared(ctx, w.Pool, w.Budget, made, permanent)
	if err != nil {
		return prepareWait, err
	}
	if !fits {
		if !said {
			preparedOutcomes.WithLabelValues("budget_full").Inc()
			w.Log.Warn("a rendition is not prepared: the made location's budget has no room for it; it is tried again on every pass, and smaller ones behind it are prepared meanwhile",
				"kind", preparedKind(made), "spec", hash, "item", made.Item, "held_bytes", held, "rendition_bytes_at_most", preparedCeiling(made), "budget", w.Budget,
				"budget_holding_every_4k_copy", w.copiesNeed, "due_behind", behind)
		}
		return prepareNoRoom, nil
	}
	priced, err := capOf(made)
	if err != nil {
		return prepareWait, err
	}
	priced.Helper, priced.Prepare = true, true
	raw, err := json.Marshal(made)
	if err != nil {
		return prepareWait, err
	}
	queue, reserve := orDefault(w.QueueTimeout, queueTimeout), orDefault(w.ReserveTimeout, reserveTimeout)
	var job int64
	var start int
	becameReady := false
	outcome := prepareWait
	err = pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		// The turn's lock before 'helpers', which viewers' jobs wait for too: nothing
		// that holds the turn's takes 'helpers'.
		if w.ReadLimits[location] > 0 {
			if err := collection.SettleReadTurn(ctx, tx, location, turnWait); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0)), pg_advisory_xact_lock(hashtextextended($1, 0))", hash); err != nil {
			return err
		}
		var gen int
		if err := tx.QueryRow(ctx, "SELECT "+currentGeneration("$1"), hash).Scan(&gen); err != nil {
			return err
		}
		var existingGen, existingMade, existingAttempts int
		var existingReady, existingEvicted *time.Time
		err := tx.QueryRow(ctx, `SELECT generation, made, ready_at, evicted_at, attempts FROM prepared_renditions WHERE spec_hash = $1`, hash).
			Scan(&existingGen, &existingMade, &existingReady, &existingEvicted, &existingAttempts)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			start = 0
		case err != nil:
			return err
		case existingEvicted != nil:
			outcome = prepareSkipped
			return nil
		case existingGen != gen:
			start = 0
		case existingReady != nil || existingAttempts >= preparedAttempts:
			outcome = prepareSkipped
			return nil
		case existingMade >= segments:
			// The measured length shrank to or below what is already stored in this generation: mark it whole.
			if _, err := tx.Exec(ctx, `UPDATE prepared_renditions
				SET segments = $2, ready_at = COALESCE(ready_at, now()), kept_at = now()
				WHERE spec_hash = $1 AND generation = $3 AND evicted_at IS NULL`, hash, segments, gen); err != nil {
				return err
			}
			becameReady = true
			outcome = prepareSkipped
			return nil
		default:
			start = existingMade
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = $1 AND `+live("j")+`)`, hash).Scan(&taken); err != nil {
			return err
		}
		if taken {
			outcome = prepareSkipped
			return nil
		}
		priced.Start = start
		if fits, err := roomToPrepare(ctx, tx, queue, reserve, priced); err != nil || !fits {
			outcome = prepareWait
			return err
		}
		// A chapter picture goes first: no worker claims a copy while one waits, and a
		// copy queued all the same would hold the read turn the picture needs.
		var pictureWaits bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM subtitle_jobs WHERE kind = 'chapters' AND state = 'queued')").Scan(&pictureWaits); err != nil {
			return err
		}
		if pictureWaits {
			// Not prepareWait, which tells the operator no worker is idle.
			outcome = prepareBusy
			return nil
		}
		if turns, shared := w.turnLocations(); slices.Contains(turns, location) {
			var playing, scanning, waiting bool
			// A viewer waiting for a pass would stop the copy at once.
			query := "SELECT " + collection.PlayingSQL + ", " + collection.ScanningSQL + ", " + viewerPassSQL("$1")
			if err := tx.QueryRow(ctx, query, location).Scan(&playing, &scanning, &waiting); err != nil {
				return err
			}
			if scanning || waiting || playing && slices.Contains(shared, location) {
				outcome = prepareBusy
				return nil
			}
		}
		if w.ReadLimits[location] > 0 {
			// The job holds the turn from here, queued, until it stops. That can be
			// hours, so films waiting for their start times go first.
			filling, err := collection.StartTimesFilling(ctx, tx)
			if err != nil {
				return err
			}
			asked, err := collection.ScanAsked(ctx, tx, location)
			if err != nil {
				return err
			}
			free := false
			if !asked && !filling {
				if free, err = collection.TakeReadTurn(ctx, tx, location, true); err != nil {
					return err
				}
			}
			if free {
				first, err := passesGoFirst(ctx, tx, location)
				if err != nil {
					return err
				}
				free = !first
			}
			if !free {
				outcome = prepareBusy
				return nil
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, permanent, etag)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (spec_hash) DO UPDATE SET
				permanent = EXCLUDED.permanent,
				etag = EXCLUDED.etag,
				segments = EXCLUDED.segments,
				generation = EXCLUDED.generation,
				made = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN 0 ELSE prepared_renditions.made END,
				ready_at = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN NULL ELSE prepared_renditions.ready_at END,
				kept_at = now(),
				evicted_at = NULL,
				attempts = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN 0 ELSE prepared_renditions.attempts END,
				error = CASE WHEN prepared_renditions.generation <> EXCLUDED.generation THEN NULL ELSE prepared_renditions.error END`,
			hash, made.Source, gen, segments, permanent, made.ETag); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, prepare,
				output_version, cost, memory, scratch, generation, kind)
			VALUES ($1, $2, 'prepare', $3, $3, true, true, $4, $5, $6, $7, $8, $9) RETURNING id`,
			hash, raw, start, playback.OutputVersion, made.Cost(), priced.Memory, priced.Scratch, gen, jobKindOf(made)).Scan(&job); err != nil {
			return err
		}
		outcome = prepareQueued
		return nil
	})
	if errors.Is(err, collection.ErrReadTurnHeld) {
		return prepareBusy, nil
	}
	if err != nil {
		return outcome, err
	}
	if becameReady {
		preparedOutcomes.WithLabelValues("ready").Inc()
	}
	if outcome == prepareWait {
		preparedOutcomes.WithLabelValues("no_idle_worker").Inc()
		w.Log.Info("a rendition is waiting to be prepared: no idle worker currently holds its memory, scratch, and idle slot",
			"kind", preparedKind(made), "width", made.Width, "height", made.Height, "codec", made.VideoCodec,
			"spec", hash, "item", made.Item, "memory_bytes", priced.Memory, "scratch_bytes", priced.Scratch,
			"due_waiting_behind", behind)
		return outcome, nil
	}
	if outcome != prepareQueued {
		return outcome, nil
	}
	preparedOutcomes.WithLabelValues("queued").Inc()
	Notify(ctx, w.Pool, jobHint)
	w.Log.Info("a rendition was queued to be prepared", "kind", preparedKind(made), "width", made.Width, "height", made.Height,
		"codec", made.VideoCodec, "job", job, "spec", hash, "item", made.Item,
		"source", made.Source, "start", start, "segments", segments)
	return prepareQueued, nil
}

// roomToPrepare says whether a prepare job fits on some worker beside the jobs it runs and those queued, each
// placed where it would go. A prepare job needs at most a whole worker (ledger.need).
func roomToPrepare(ctx context.Context, tx pgx.Tx, queue, reserve time.Duration, job capJob) (bool, error) {
	nodes, jobs, err := readCapacity(ctx, tx, capQuery{Filter: "true", Queue: queue, Reserve: reserve})
	if err != nil {
		return false, err
	}
	l := newLedger(nodes, jobs, func(capJob) bool { return true })
	l.placeQueued(jobs, func(capJob) bool { return true })
	_, placed := l.place(job)
	return placed, nil
}
