//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

const seededLengthMs = 600_000

var (
	seededPicture = media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		BitDepth: 8, FrameRate: 24, LengthMs: seededLengthMs}
	dtsHDMA = media.Track{Index: 1, Kind: "audio", Codec: "dts", Profile: "DTS-HD MA", Channels: 8,
		SampleRate: 48000, Language: "eng", Default: true}
)

// seedFilm is a film with one version, with its versions as Play is handed them.
func seedFilm(t *testing.T, pool *pgxpool.Pool, picture media.Picture, tracks ...media.Track) (string, []collection.Version) {
	t.Helper()
	item := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind) VALUES ($1, 'film')`, item); err != nil {
		t.Fatal(err)
	}
	seedVersion(t, pool, item, picture, tracks...)
	return item, versionsOf(t, pool, item, 1)
}

// seedVersion adds a copy of the film that was read and checked, as a Play finds
// it. Its path and location are recognisable, so a check can look for them in
// what an operator sees.
func seedVersion(t *testing.T, pool *pgxpool.Pool, item string, picture media.Picture, tracks ...media.Track) {
	t.Helper()
	reading, err := json.Marshal(media.Reading{Picture: &picture, Tracks: tracks})
	if err != nil {
		t.Fatal(err)
	}
	var keyframes []int64
	for tick := int64(0); tick < seededLengthMs*ticksPerMs; tick += 2000 * ticksPerMs {
		keyframes = append(keyframes, tick)
	}
	copyID, readingID := uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(context.Background(), `WITH read AS (INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token,
				track_list_id, state, keyframe_state, container, length_ms, start_ms, tracks, chapters, keyframes, video_end, reader,
				peak_bps, video_peak_bps, init_bytes, peak_exact)
			VALUES ($3, 'video', $3::uuid::text, 'f', $2, 'etag', $4, 'read', 'read', 'mp4', $5, 0, $6, '[]', $7, $8, 1,
				8000000, 7000000, 1000, true))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key, state,
			reading_id, checked_token, seen_token)
		VALUES ($2, $1, 'private-location', 'private-folder/Private Title ' || $2::uuid::text || '.mp4', 'etag', 600000000, $3::uuid::text, '', 'present',
			$3, 'etag', 'etag')`,
		item, copyID, readingID, uuid.NewString(), seededLengthMs, reading, keyframes, seededLengthMs*ticksPerMs); err != nil {
		t.Fatal(err)
	}
}

func versionsOf(t *testing.T, pool *pgxpool.Pool, item string, want int) []collection.Version {
	t.Helper()
	versions, err := collection.Versions(context.Background(), pool, item)
	if err != nil || len(versions) != want {
		t.Fatalf("the seeded film has versions %v (%v); want %d", versions, err, want)
	}
	return versions
}

// seedWorker is a worker with room for any conversion here. No process holds its
// liveness lock, so it is registered unlocked.
func seedWorker(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO transcode_nodes (id, roles, store, slots, cores, locked, output_version, memory_budget, scratch_budget)
		VALUES ('worker-1', 'worker', '', 8, 64, false, $1, 1099511627776, 1099511627776)`, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}
}

func explainService(pool *pgxpool.Pool) *Service {
	return &Service{Pool: pool, Silence: time.Minute, Log: slog.New(slog.DiscardHandler), Making: &transcode.Jobs{Pool: pool}}
}

// mp4Browser plays H.264 in MP4 with stereo AAC sound, and no DTS.
func mp4Browser() Device {
	device := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	device.File.Containers = []string{"mp4"}
	device.File.SubtitlesByContainer = map[string][]string{"mp4": {"subrip"}}
	device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}}
	return device
}

func TestDryRunShowsTheSoundConvertedForADeviceThatCannotPlayIt(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	title, versions := seedFilm(t, pool, seededPicture, dtsHDMA)
	service := explainService(pool)

	got, err := service.Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: mp4Browser()})
	if err != nil {
		t.Fatal(err)
	}
	want := &Delivery{VersionID: versions[0].ID, Way: "audio-conversion", Ranked: "picture-copied", Why: []string{"sound-not-played", "fewer-channels"},
		Picture:     DeliveredPicture{Sent: "as-it-is", Codec: "h264", Width: 1920, Height: 1080, Shown: "sdr"},
		Sound:       DeliveredSound{Sent: "converted", Codec: "aac", Channels: 2, From: "dts 8ch"},
		AudioLayout: "combined", CombinedReason: "single-audio-copy"}
	if got.Refused != "" || !reflect.DeepEqual(got.Delivery, want) {
		t.Errorf("the browser is answered %q and %+v; want %+v", got.Refused, got.Delivery, want)
	}
	rejected := []PassedOver{{Way: "file", Why: "sound-not-played"}}
	if len(got.Versions) != 1 || !reflect.DeepEqual(got.Versions[0].Rejected, rejected) {
		t.Errorf("the browser's rejected ways are %+v; want %+v", got.Versions, rejected)
	}

	// The same film to a player that decodes DTS is sent as it is.
	tv := mp4Browser()
	tv.Audio = []AudioCapability{{Codec: "dts", MaxChannels: 8}}
	got, err = service.Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: tv})
	if err != nil {
		t.Fatal(err)
	}
	want = &Delivery{VersionID: versions[0].ID, Way: "file", Ranked: "plays-as-it-is",
		Picture: DeliveredPicture{Sent: "as-it-is", Codec: "h264", Width: 1920, Height: 1080, Shown: "sdr"},
		Sound:   DeliveredSound{Sent: "as-it-is", Codec: "dts", Channels: 8}}
	if got.Refused != "" || !reflect.DeepEqual(got.Delivery, want) {
		t.Errorf("the TV is answered %q and %+v; want %+v", got.Refused, got.Delivery, want)
	}
	if len(got.Versions) != 1 || len(got.Versions[0].Rejected) != 0 {
		t.Errorf("the TV's file is ranked first, yet ways are listed above it: %+v", got.Versions)
	}
}

// With no worker, the dry run still says what would be sent, and that admission
// refuses it now.
func TestDryRunSaysWhatItWouldSendWhenNoWorkerTakesIt(t *testing.T) {
	pool := ownPlaybackPool(t)
	title, versions := seedFilm(t, pool, seededPicture, dtsHDMA)

	got, err := explainService(pool).Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: mp4Browser()})
	if err != nil {
		t.Fatal(err)
	}
	if got.Refused != CannotConvertNow || got.Delivery != nil {
		t.Errorf("with no worker the answer is %q and %+v; want %q and nothing sent", got.Refused, got.Delivery, CannotConvertNow)
	}
	if len(got.Versions) != 1 || got.Versions[0].Way != "audio-conversion" || got.Versions[0].Cause != "no_worker" {
		t.Errorf("the version is explained as %+v; want the audio conversion it would send, refused for no_worker", got.Versions)
	}
}

// looks counts the transactions begun on a pool: each look at capacity is one.
type looks struct{ atomic.Int32 }

func (l *looks) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "begin") {
		l.Add(1)
	}
	return ctx
}

func (*looks) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A Play gives a worker that has lost its liveness lock a moment to take it
// again. A simulation says what it sees and waits for none.
func TestSimulateDoesNotWaitForAWorkerThatLostItsLock(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	title, versions := seedFilm(t, pool, seededPicture, dtsHDMA)
	counted := &looks{}
	config := pool.Config()
	config.ConnConfig.Tracer = counted
	capacity, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(capacity.Close)
	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: capacity}
	looksOfOneSimulation := func() int32 {
		before := counted.Load()
		got, err := service.Simulate(ctx, Request{TitleID: title, Versions: versions, Device: mp4Browser()})
		if err != nil || got.Refused != CannotConvertNow {
			t.Fatalf("Simulate = %+v (%v); want a conversion no worker takes", got, err)
		}
		return counted.Load() - before
	}

	withNoWorker := looksOfOneSimulation() // There is nothing to wait for.
	seedWorker(t, pool)
	if _, err := pool.Exec(ctx, "UPDATE transcode_nodes SET locked = true"); err != nil {
		t.Fatal(err)
	}
	if got := looksOfOneSimulation(); withNoWorker == 0 || got != withNoWorker {
		t.Errorf("a simulation looked %d times beside a worker that lost its lock and %d times with no worker; want as many", got, withNoWorker)
	}
}

// seedViewer is a signed-in device, as a real Play is asked by.
func seedViewer(t *testing.T, pool *pgxpool.Pool) Who {
	t.Helper()
	who := Who{AccountID: uuid.NewString(), ProfileID: uuid.NewString(), DeviceID: uuid.NewString()}
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, issuer, subject, name, email, state) VALUES ($1::uuid, 'https://id.example.test', $2, 'Private Person', 'private-person@example.test', 'active')`,
			[]any{who.AccountID, who.AccountID}},
		{`INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, 'Private Person')`,
			[]any{who.ProfileID, who.AccountID}},
		{`INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', '\\x07', 'Private Phone')`,
			[]any{who.DeviceID, who.AccountID, who.ProfileID}},
	} {
		if _, err := pool.Exec(context.Background(), statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	return who
}

// stored is every row the database holds, each with the transaction that wrote
// it, so a write that leaves a row's values as they were still shows.
func stored(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	ctx := context.Background()
	found, err := pool.Query(ctx, `SELECT quote_ident(tablename) FROM pg_tables WHERE schemaname = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(found, pgx.RowTo[string])
	if err != nil || len(tables) == 0 {
		t.Fatalf("the database has tables %v (%v)", tables, err)
	}
	held := map[string]string{}
	for _, table := range tables {
		var rows string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(xmin::text || ' ' || held::text, E'\n' ORDER BY held::text), '') FROM `+table+` held`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		held[table] = rows
	}
	return held
}

// written is the tables whose rows differ, by name.
func written(before, after map[string]string) []string {
	var tables []string
	for table, rows := range after {
		if before[table] != rows {
			tables = append(tables, table)
		}
	}
	slices.Sort(tables)
	return tables
}

// dryThenReal weighs the request dry, which may write nothing, then as a real
// Play of the same, which must write the named tables: that shows the dry run had
// each of those writes to leave out.
func dryThenReal(t *testing.T, pool *pgxpool.Pool, request Request, writes ...string) Explanation {
	t.Helper()
	who := seedViewer(t, pool)
	service := explainService(pool)
	before := stored(t, pool)

	explained, err := service.Simulate(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if tables := written(before, stored(t, pool)); len(tables) != 0 {
		t.Errorf("the dry run wrote to %v", tables)
	}
	if said, err := json.Marshal(explained); err != nil || strings.Contains(string(said), "unexplained") {
		t.Errorf("the dry run leaves a way it passed over without its reason: %s (%v)", said, err)
	}

	if _, err := service.Start(context.Background(), who, request); err != nil {
		t.Fatal(err)
	}
	tables := written(before, stored(t, pool))
	for _, table := range writes {
		if !slices.Contains(tables, table) {
			t.Errorf("the real Play wrote to %v, not to %s: this check could not see a dry run that did", tables, table)
		}
	}
	return explained
}

// A Play under a data cap the film's bounded peak is over queues a count of its
// packets, expires jobs that waited too long for a worker, and reserves room for
// the re-encode it starts. A dry run does none of it.
func TestDryRunUnderADataCapWritesNothingAPlayWrites(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	title, versions := seedFilm(t, pool, seededPicture, stereo)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE readings SET peak_exact = false"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, created_at)
		VALUES ('waited', '{}', 'gone', 0, 0, $1, 'queued', now() - interval '1 hour')`, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}

	got := dryThenReal(t, pool, Request{TitleID: title, Versions: versions, Device: mp4Browser(), MaxBitrate: 4_000_000},
		"peak_scans", "playbacks", "transcode_jobs")

	if got.Delivery == nil || got.Delivery.Way != "live" || got.Delivery.Picture.Sent != "re-encoded" || got.MaxBitrate != 4_000_000 {
		t.Fatalf("under the cap the dry run sends %+v (cap %d); want the picture re-encoded", got.Delivery, got.MaxBitrate)
	}
	if file := (PassedOver{Way: "file", Why: "data-cap-counting"}); len(got.Versions) != 1 || !slices.Contains(got.Versions[0].Rejected, file) {
		t.Errorf("the rejected ways are %+v; want %+v", got.Versions, file)
	}
	if peak := got.Versions[0].Evidence.Peak; peak != "bound" {
		t.Errorf("the peak's evidence is %q; want bound", peak)
	}
}

// keepRendition stores the film's prepared rendition whole, as the preparer
// leaves one, last chosen by a Play twenty days ago.
func keepRendition(t *testing.T, pool *pgxpool.Pool, title string, version collection.Version) {
	t.Helper()
	ctx := context.Background()
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("the seeded film has copies %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, version.ID, copies[0].Reading.Picture, version.LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	rendition, ok := transcode.PreparedSpec(version.ID, copies[0], length, measured)
	if !ok {
		t.Fatal("the seeded film has no prepared rendition")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, 1, 1, now(), now() - interval '20 days')`, rendition.Hash()); err != nil {
		t.Fatal(err)
	}
}

// A Play that takes a ready prepared rendition starts its keep again. A dry run
// does not.
func TestDryRunOfAPreparedRenditionDoesNotKeepIt(t *testing.T) {
	pool := ownPlaybackPool(t)
	uhd := media.Picture{Codec: "hevc", Profile: "Main", Level: 150, Width: 3840, Height: 2160, BitDepth: 8,
		FrameRate: 24, LengthMs: seededLengthMs}
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	title, versions := seedFilm(t, pool, uhd, stereo)
	keepRendition(t, pool, title, versions[0])

	got := dryThenReal(t, pool, Request{TitleID: title, Versions: versions, Device: mp4Browser()},
		"playbacks", "prepared_renditions")

	if got.Delivery == nil || got.Delivery.Way != "prepared" || got.Delivery.Picture.From != "hevc 3840x2160 sdr" {
		t.Errorf("the dry run sends %+v (refused %q); want the prepared rendition of the 4K film", got.Delivery, got.Refused)
	}
}

// keptExplanation is why the playback was chosen, as it is stored with it.
func keptExplanation(t *testing.T, pool *pgxpool.Pool, playbackID string) (Explanation, string) {
	t.Helper()
	var kept string
	if err := pool.QueryRow(context.Background(), "SELECT plan->>'explain' FROM playbacks WHERE id = $1::uuid", playbackID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	var explained Explanation
	if err := json.Unmarshal([]byte(kept), &explained); err != nil {
		t.Fatalf("the playback keeps %q: %v", kept, err)
	}
	return explained, kept
}

// A real Play keeps why it chose with its playback, the same as a dry run says,
// for as long as the playback's record is kept, and nothing in it names a
// viewer, a file or a link.
func TestPlayKeepsWhyItChoseWithItsPlayback(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	title, versions := seedFilm(t, pool, seededPicture, dtsHDMA)
	who := seedViewer(t, pool)
	service := explainService(pool)
	request := Request{TitleID: title, Versions: versions, Device: mp4Browser()}
	ctx := context.Background()

	started, err := service.Start(ctx, who, request)
	if err != nil {
		t.Fatal(err)
	}
	explained, kept := keptExplanation(t, pool, started.ID)
	dry, err := service.Simulate(ctx, request)
	if err != nil || !reflect.DeepEqual(explained, dry) {
		t.Errorf("the playback keeps %+v, and a dry run of the same Play says %+v (%v)", explained, dry, err)
	}
	for _, private := range []string{"private-location", "private-folder", "Private", "private-person", "example.test",
		started.Secret, who.AccountID, who.ProfileID, who.DeviceID} {
		if strings.Contains(kept, private) {
			t.Errorf("the kept explanation holds %q: %s", private, kept)
		}
	}
	if _, err := service.OpenLink(ctx, started.Secret); err != nil {
		t.Errorf("the playback's link no longer opens beside its explanation: %v", err)
	}

	if _, err := pool.Exec(ctx, "UPDATE playbacks SET ended_at = now() - interval '8 days'"); err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteOld(ctx); err != nil {
		t.Fatal(err)
	}
	var held int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM playbacks").Scan(&held); err != nil || held != 0 {
		t.Errorf("%d playbacks are held eight days after ending (%v)", held, err)
	}
}

// Where the machines cannot keep up with the larger HDR re-encodes, the record
// says which sizes they were too slow for and sends the next that holds, and
// where a job set the copy's index aside it says the picture could not be
// copied. A Play that steps down says the same as a dry run of it.
func TestARecordNamesTheSizesTheMachinesWereTooSlowForAndTheWithdrawnIndex(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	film := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	title, versions := seedFilm(t, pool, film, stereo)
	ctx := context.Background()
	// A machine that makes this film's 1080p HDR picture and no larger one.
	if _, err := pool.Exec(ctx, "UPDATE transcode_nodes SET cores = 8"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE readings SET keyframe_state = 'none', keyframes = '{}', dropped_keyframes = '{0}'"); err != nil {
		t.Fatal(err)
	}
	player := renditionDevice(renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	player.Delivery = []string{"hls"}
	request := Request{TitleID: title, Versions: versions, Device: player}
	who := seedViewer(t, pool)
	service := explainService(pool)

	dry, err := service.Simulate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	want := []PassedOver{
		{Way: "file", Why: "container-not-played"},
		{Way: "copy", Why: "keyframe-index-withdrawn"},
		{Way: "live av1 hdr10", Why: "no-box-fits"},
		{Way: "live hevc hdr10 3840x2160", Why: "machines-too-slow"},
		{Way: "live hevc hdr10 2560x1440", Why: "machines-too-slow"},
	}
	if dry.Delivery == nil || dry.Delivery.Picture.Width != 1920 || dry.Delivery.Picture.Shown != "hdr10" {
		t.Fatalf("the machine is sent %+v (refused %q); want the 1080p HDR picture", dry.Delivery, dry.Refused)
	}
	if len(dry.Versions) != 1 || !reflect.DeepEqual(dry.Versions[0].Rejected, want) || dry.Versions[0].Evidence.Index != "withdrawn" {
		t.Errorf("the version is explained as %+v; want %+v above what is sent, and a withdrawn index", dry.Versions, want)
	}

	started, err := service.Start(ctx, who, request)
	if err != nil {
		t.Fatal(err)
	}
	if real, _ := keptExplanation(t, pool, started.ID); !reflect.DeepEqual(real, dry) {
		t.Errorf("the Play keeps %+v, and a dry run says %+v", real, dry)
	}
}

// A copy that failed for the film's own reason is remembered, and the record
// says that, never the failure's own words, which can hold a path.
func TestARecordSaysAConversionFailedBeforeWithoutTheFailuresWords(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	title, versions := seedFilm(t, pool, seededPicture, dtsHDMA)
	if _, err := pool.Exec(context.Background(), `INSERT INTO copy_failures (copy_id, token, failure, attempts)
		SELECT id, checked_token, '/private-folder/Private Title.mp4: invalid data', 2 FROM media_sources`); err != nil {
		t.Fatal(err)
	}

	got, err := explainService(pool).Simulate(context.Background(), Request{TitleID: title, Versions: versions, Device: mp4Browser()})
	if err != nil {
		t.Fatal(err)
	}
	want := []PassedOver{
		{Way: "file", Why: "sound-not-played"},
		{Way: "copy", Why: "failed-before"},
		{Way: "live h264 sdr 1920x1080", Why: "failed-before"},
	}
	if got.Delivery != nil || got.Refused == "" || len(got.Versions) != 1 || !reflect.DeepEqual(got.Versions[0].Rejected, want) {
		t.Errorf("the film that failed to convert is answered %q, %+v and %+v; want nothing sent and %+v",
			got.Refused, got.Delivery, got.Versions, want)
	}
	if said, err := json.Marshal(got); err != nil || strings.Contains(string(said), "Private") {
		t.Errorf("the explanation holds the failure's words: %s (%v)", said, err)
	}
}

// A title with many versions is recorded as eight of them: the one sent first,
// each other saying why it ranks below, and how many were left out.
func TestARecordHoldsEightVersionsAndSaysHowManyItLeftOut(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	smaller := seededPicture
	smaller.Width, smaller.Height = 1280, 720
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	title, _ := seedFilm(t, pool, smaller, stereo)
	for range 7 {
		seedVersion(t, pool, title, smaller, stereo)
	}
	// Listed last of nine, and the one sent.
	seedVersion(t, pool, title, seededPicture, stereo)

	got, err := explainService(pool).Simulate(context.Background(),
		Request{TitleID: title, Versions: versionsOf(t, pool, title, 9), Device: mp4Browser()})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Versions) != 8 || got.MoreVersions != 1 {
		t.Fatalf("the record holds %d versions and says %d more; want 8 and 1", len(got.Versions), got.MoreVersions)
	}
	if got.Delivery == nil || got.Delivery.Picture.Width != 1920 || got.Versions[0].VersionID != got.Delivery.VersionID || got.Versions[0].Below != "" {
		t.Fatalf("it sends %+v and lists %+v first; want the 1080p version both times", got.Delivery, got.Versions[0])
	}
	for _, other := range got.Versions[1:] {
		if other.Way != "file" || other.Below != "larger-picture" {
			t.Errorf("another version is explained as %+v; want the file it would send, below for its smaller picture", other)
		}
	}
}

// A picture subtitle the app draws from images goes beside the film, which is
// sent as it is, and the record says so.
func TestARecordSaysAPictureSubtitleSentAsImages(t *testing.T) {
	pool := ownPlaybackPool(t)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	pictures := media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}
	title, versions := seedFilm(t, pool, seededPicture, stereo, pictures)
	device := mp4Browser()
	device.Subtitles.ExternalBitmap = []string{bitmapCuesPNG}
	picked := versions[0].Tracks[1].ID

	got, err := explainService(pool).Simulate(context.Background(),
		Request{TitleID: title, Versions: versions, Device: device, SubtitleTrackID: &picked})
	if err != nil {
		t.Fatal(err)
	}
	if got.Delivery == nil || got.Delivery.Way != "file" || got.Delivery.Subtitle != "bitmap-cues" {
		t.Errorf("the picked pictures are explained as %q and %+v; want the file, with the subtitle as bitmap-cues", got.Refused, got.Delivery)
	}
}

// On file delivery, a picture subtitle whose format is listed in
// device.file.subtitlesByContainer stays in-file with its fileOrder even when the client
// also declares bitmap-cues-png: Play and Simulate agree, the stored plan omits
// it from bitmap, cue requests answer TrackUnavailable, and no extraction job
// is queued. On HLS delivery or when the format is omitted from
// device.file.subtitlesByContainer, it is delivered as bitmap-cues as before.
func TestPictureSubtitleInFileSubtitlesMatchesAcrossPlayAndSimulate(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	service := explainService(pool)
	who := seedViewer(t, pool)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	pgs := media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}
	title, versions := seedFilm(t, pool, seededPicture, stereo, pgs)
	picked := versions[0].Tracks[1].ID

	nativeFile := mp4Browser()
	nativeFile.File.SubtitlesByContainer = map[string][]string{"mp4": {"hdmv_pgs_subtitle"}}
	nativeFile.Subtitles.ExternalBitmap = []string{bitmapCuesPNG}

	noNativeFile := mp4Browser()
	noNativeFile.File.SubtitlesByContainer = map[string][]string{"mp4": {"subrip"}}
	noNativeFile.Subtitles.ExternalBitmap = []string{bitmapCuesPNG}

	hlsWithNative := mp4Browser()
	hlsWithNative.Delivery = []string{"hls"}
	hlsWithNative.File.SubtitlesByContainer = map[string][]string{"mp4": {"hdmv_pgs_subtitle"}}
	hlsWithNative.Subtitles.ExternalBitmap = []string{bitmapCuesPNG}

	webClient := mp4Browser()
	webClient.File.SubtitlesByContainer = nil
	webClient.Subtitles.ExternalBitmap = []string{bitmapCuesPNG}

	for _, tc := range []struct {
		name           string
		device         Device
		wantWay        string
		wantSub        string
		wantFileOrder  bool
		wantExplainSub string
		wantInPlan     bool
	}{
		{"file with native format and bitmap-cues-png", nativeFile, "file", "in-file", true, "", false},
		{"file without native format and bitmap-cues-png", noNativeFile, "file", "bitmap-cues", false, "bitmap-cues", true},
		{"hls with native format and bitmap-cues-png", hlsWithNative, "hls", "bitmap-cues", false, "bitmap-cues", true},
		{"web client with no picture formats", webClient, "file", "bitmap-cues", false, "bitmap-cues", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{TitleID: title, Versions: versions, Device: tc.device, SubtitleTrackID: &picked}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if started.Delivery != tc.wantWay {
				t.Fatalf("Start delivery = %q, want %q", started.Delivery, tc.wantWay)
			}
			if len(started.Subtitles) != 1 {
				t.Fatalf("Start subtitles = %+v, want 1 track", started.Subtitles)
			}
			sub := started.Subtitles[0]
			if sub.Delivery != tc.wantSub || (sub.FileOrder != nil) != tc.wantFileOrder || (tc.wantFileOrder && *sub.FileOrder != 0) {
				t.Errorf("Start subtitle = %+v, want delivery=%q fileOrder=%v", sub, tc.wantSub, tc.wantFileOrder)
			}

			sim, err := service.Simulate(ctx, req)
			if err != nil {
				t.Fatalf("Simulate: %v", err)
			}
			if sim.Delivery == nil || sim.Delivery.Subtitle != tc.wantExplainSub {
				t.Errorf("Simulate delivery.Subtitle = %+v, want %q", sim.Delivery, tc.wantExplainSub)
			}

			var rawPlan []byte
			if err := pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&rawPlan); err != nil {
				t.Fatal(err)
			}
			var stored recordedPlan
			if err := json.Unmarshal(rawPlan, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Explain.Delivery == nil || stored.Explain.Delivery.Subtitle != tc.wantExplainSub {
				t.Errorf("Play stored explain.delivery.Subtitle = %+v, want %q", stored.Explain.Delivery, tc.wantExplainSub)
			}
			_, inPlan := stored.Bitmap[picked]
			if inPlan != tc.wantInPlan {
				t.Errorf("stored plan.Bitmap[%s] present=%v, want %v (bitmap=%v)", picked, inPlan, tc.wantInPlan, stored.Bitmap)
			}
			if !tc.wantInPlan {
				if _, err := service.bitmapStream(Link{TitleID: title, Plan: stored.Plan}, picked); !errors.Is(err, TrackUnavailable) {
					t.Errorf("bitmapStream(%s) err = %v, want TrackUnavailable", picked, err)
				}
				var jobs int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1 AND key LIKE '%.bitmap.json'`, title).Scan(&jobs); err != nil {
					t.Fatal(err)
				}
				if jobs != 0 {
					t.Errorf("subtitle_jobs count = %d, want 0", jobs)
				}
			}
		})
	}
}

// device.file.subtitlesByContainer decides in-file vs bitmap-cues/webvtt per
// container across both Play and Simulate.
// when provided.
func TestSubtitlesByContainerMatchesAcrossPlayAndSimulate(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	ctx := context.Background()
	service := explainService(pool)
	who := seedViewer(t, pool)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	srt := media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}
	pgs := media.Track{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}

	mkvTitle, mkvVersions := seedFilm(t, pool, seededPicture, stereo, srt, pgs)
	if _, err := pool.Exec(ctx, `UPDATE readings SET container = 'mkv' WHERE id = (SELECT reading_id FROM media_sources WHERE item_id = $1::uuid)`, mkvTitle); err != nil {
		t.Fatal(err)
	}
	tsTitle, tsVersions := seedFilm(t, pool, seededPicture, stereo, srt, pgs)
	if _, err := pool.Exec(ctx, `UPDATE readings SET container = 'ts' WHERE id = (SELECT reading_id FROM media_sources WHERE item_id = $1::uuid)`, tsTitle); err != nil {
		t.Fatal(err)
	}

	device := Device{
		Delivery: []string{"file"},
		File: FileCapability{
			Containers:   []string{"mkv", "ts"},
			ChoosesAudio: true,
			SubtitlesByContainer: map[string][]string{
				"mkv": {"subrip", "hdmv_pgs_subtitle"},
				"ts":  {"dvb_subtitle"},
			},
		},
		Video: []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 42, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{
			ExternalText:   []string{"webvtt"},
			ExternalBitmap: []string{bitmapCuesPNG},
		},
	}

	for _, tc := range []struct {
		name           string
		title          string
		versions       []collection.Version
		pickIndex      int
		wantDelivery   string
		wantFileOrder  *int
		wantExplainSub string
		wantInPlan     bool
	}{
		{"mkv pgs stays in-file", mkvTitle, mkvVersions, 2, "in-file", media.Ptr(1), "", false},
		{"ts pgs falls back to bitmap-cues", tsTitle, tsVersions, 2, "bitmap-cues", nil, "bitmap-cues", true},
		{"mkv subrip stays in-file", mkvTitle, mkvVersions, 1, "in-file", media.Ptr(0), "", false},
		{"ts subrip falls back to webvtt", tsTitle, tsVersions, 1, "webvtt", nil, "webvtt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			picked := tc.versions[0].Tracks[tc.pickIndex].ID
			req := Request{TitleID: tc.title, Versions: tc.versions, Device: device, SubtitleTrackID: &picked}
			started, err := service.Start(ctx, who, req)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			var got TrackSent
			for _, sub := range started.Subtitles {
				if sub.TrackID == picked {
					got = sub
				}
			}
			if got.Delivery != tc.wantDelivery || !reflect.DeepEqual(got.FileOrder, tc.wantFileOrder) {
				t.Errorf("Start track = %+v, want delivery=%q fileOrder=%v", got, tc.wantDelivery, tc.wantFileOrder)
			}
			sim, err := service.Simulate(ctx, req)
			if err != nil {
				t.Fatalf("Simulate: %v", err)
			}
			if sim.Delivery == nil || sim.Delivery.Subtitle != tc.wantExplainSub {
				t.Errorf("Simulate delivery.Subtitle = %+v, want %q", sim.Delivery, tc.wantExplainSub)
			}
			var rawPlan []byte
			if err := pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid`, started.ID).Scan(&rawPlan); err != nil {
				t.Fatal(err)
			}
			var stored recordedPlan
			if err := json.Unmarshal(rawPlan, &stored); err != nil {
				t.Fatal(err)
			}
			if _, inPlan := stored.Bitmap[picked]; inPlan != tc.wantInPlan {
				t.Errorf("stored plan.Bitmap[%s] present=%v, want %v (bitmap=%v)", picked, inPlan, tc.wantInPlan, stored.Bitmap)
			}
			if tc.wantDelivery == "in-file" {
				if _, err := service.bitmapStream(Link{TitleID: tc.title, Plan: stored.Plan}, picked); !errors.Is(err, TrackUnavailable) {
					t.Errorf("bitmapStream(%s) err = %v, want TrackUnavailable", picked, err)
				}
			}
		})
	}
}

// One look lists only the newest ten of a title's Plays, and what a Play kept
// goes with its playback, a week after it ended.
func TestKeptExplanationsAreBoundedAndGoWithTheirPlayback(t *testing.T) {
	pool := ownPlaybackPool(t)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	title, versions := seedFilm(t, pool, seededPicture, stereo)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE items SET name = 'Kept Tide', name_key = 'film|' || $2 || '|2001|' WHERE id = $1::uuid",
		title, collection.Fold("Kept Tide")); err != nil {
		t.Fatal(err)
	}
	who := seedViewer(t, pool)
	service := explainService(pool)
	var newest string
	for range 11 {
		started, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: mp4Browser()})
		if err != nil {
			t.Fatal(err)
		}
		newest = started.ID
	}

	kept, err := KeptExplanations(ctx, pool, "Kept Tide")
	if err != nil || len(kept) != 10 || kept[0].Playback != newest {
		t.Fatalf("of eleven Plays %d are listed, %+v (%v); want the newest ten, newest first", len(kept), kept, err)
	}

	// A Play whose kept record is JSON null has nothing to say.
	if _, err := pool.Exec(ctx, "UPDATE playbacks SET plan = jsonb_set(plan, '{explain}', 'null') WHERE id = $1::uuid", newest); err != nil {
		t.Fatal(err)
	}
	kept, err = KeptExplanations(ctx, pool, "Kept Tide")
	if err != nil || len(kept) != 10 || kept[0].Playback == newest {
		t.Errorf("after the newest lost its record %d are listed, the newest of them %+v (%v); want ten older ones", len(kept), kept, err)
	}

	if _, err := pool.Exec(ctx, "UPDATE playbacks SET ended_at = now() - interval '8 days'"); err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteOld(ctx); err != nil {
		t.Fatal(err)
	}
	if kept, err = KeptExplanations(ctx, pool, "Kept Tide"); err != nil || len(kept) != 0 {
		t.Errorf("eight days after they ended %d Plays still say why (%v); want none", len(kept), err)
	}
}

// A refused Play leaves a failure record, which also feeds the autoscaler. A
// refused dry run leaves none.
func TestADryRunThatIsRefusedLeavesNoFailureRecord(t *testing.T) {
	pool := ownPlaybackPool(t)
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	dry, dryVersions := seedFilm(t, pool, seededPicture, stereo, dtsHDMA)
	played, playedVersions := seedFilm(t, pool, seededPicture, dtsHDMA)
	service := explainService(pool)
	ctx := context.Background()
	device := mp4Browser()
	device.File.Containers = []string{"mkv"} // No file to send, and no worker to convert it.

	if got, err := service.Simulate(ctx, Request{TitleID: dry, Versions: dryVersions, Device: device}); err != nil || got.Refused == "" {
		t.Fatalf("the dry run answers %+v (%v); want a refusal", got, err)
	}
	if _, err := service.Start(ctx, seedViewer(t, pool), Request{TitleID: played, Versions: playedVersions, Device: device}); err == nil {
		t.Fatal("the real Play was not refused")
	}
	failures := func(title string) (count int) {
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", title).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	// The one writer keeps the order records were handed to it, so a record of the
	// dry run would be written by the time the real Play's is.
	servertest.WaitUntil(t, "the real Play's failure record", func() bool { return failures(played) == 1 })
	if count := failures(dry); count != 0 {
		t.Errorf("the dry run left %d failure records", count)
	}
}
