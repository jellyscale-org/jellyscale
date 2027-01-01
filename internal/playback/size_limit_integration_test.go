//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

var englishStereo = media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}

// holdCores leaves the seeded worker with free of its 64 cores for new work.
func holdCores(t *testing.T, pool *pgxpool.Pool, free float64) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, worker, lease_expires_at, start_segment, next_segment, output_version, state, cost, memory, scratch)
		VALUES ('existing-job', '{}', 'existing-owner', 'worker-1', now() + interval '1 hour', 0, 1, $1, 'running', 64 - $2::float8, 1, 1)`,
		spec.OutputVersion, free); err != nil {
		t.Fatal(err)
	}
}

func TestABusyWorkerConvertsAtASmallerSizeUnderASizeLimit(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	// A conversion is priced by its film and hardly by its output: tone mapping
	// 4K costs less only at 720p and under.
	picture := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, versions := seedFilm(t, pool, picture, englishStereo)
	// Room for 720p, none for 1080p.
	holdCores(t, pool, 3)
	service := explainService(pool)
	who := seedViewer(t, pool)
	request := Request{TitleID: title, Versions: versions, Device: mp4Browser()}

	if _, err := service.Start(context.Background(), who, request); !errors.Is(err, MachinesBusy) {
		t.Fatalf("Play without a size limit on a busy worker: %v, want %s", err, MachinesBusy)
	}
	request.MaxPicture = spec.Box{Width: 1920, Height: 1080}
	started, err := service.Start(context.Background(), who, request)
	if err != nil {
		t.Fatalf("Play with a size limit on a busy worker: %v", err)
	}
	if started.Picture.Width != 1280 || started.Picture.Height != 720 {
		t.Fatalf("picture sent = %dx%d, want 1280x720", started.Picture.Width, started.Picture.Height)
	}
}

func TestANamedVersionIsNotSwappedUnderASizeLimit(t *testing.T) {
	pool := ownPlaybackPool(t)
	small := seededPicture
	small.Width, small.Height = 1280, 720
	title, versions := seedFilm(t, pool, small, englishStereo)
	smallID := versions[0].ID
	namedID := seedReencodeOnlyVersion(t, pool, title, seededPicture, englishStereo)
	versions = versionsOf(t, pool, title, 2)
	request := Request{TitleID: title, Versions: versions, Device: mp4Browser(), VersionID: namedID}

	// No worker: the named version can't be converted.
	without, err := explainService(pool).Simulate(context.Background(), request)
	if err != nil || without.Delivery == nil || without.Delivery.VersionID != smallID {
		t.Fatalf("without a size limit: %+v, %v, want the other version to stand in", without, err)
	}
	request.MaxPicture = spec.Box{Width: 1280, Height: 720}
	limited, err := explainService(pool).Simulate(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if limited.Delivery != nil || limited.Refused != CannotConvertNow {
		t.Fatalf("with a size limit: delivery %+v, refused %q, want %s and no other version", limited.Delivery, limited.Refused, CannotConvertNow)
	}
}

// h2644KClient plays H.264 files and streams up to 4K.
func h2644KClient() Device {
	device := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 3840, 3840, "sdr"))
	device.File.Containers = []string{"mp4"}
	return device
}

// seedSizes is a title with one H.264 MP4 version of each size, and their ids in
// the order given.
func seedSizes(t *testing.T, pool *pgxpool.Pool, sizes ...spec.Box) (string, []collection.Version, []string) {
	t.Helper()
	picture := seededPicture
	picture.Width, picture.Height = sizes[0].Width, sizes[0].Height
	title, versions := seedFilm(t, pool, picture, englishStereo)
	ids := []string{versions[0].ID}
	for _, size := range sizes[1:] {
		seen := mustVersions(t, pool, title)
		picture.Width, picture.Height = size.Width, size.Height
		seedVersion(t, pool, title, picture, englishStereo)
		for _, id := range mustVersions(t, pool, title) {
			if !slices.Contains(seen, id) {
				ids = append(ids, id)
			}
		}
	}
	return title, versionsOf(t, pool, title, len(sizes)), ids
}

// setCopyPeak sets the measured peak rate of the version's file.
func setCopyPeak(t *testing.T, pool *pgxpool.Pool, versionID string, bits int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE readings SET peak_bps = $2, video_peak_bps = $2 WHERE id = $1::uuid`, versionID, bits); err != nil {
		t.Fatal(err)
	}
}

var (
	uhd = spec.Box{Width: 3840, Height: 2160}
	fhd = spec.Box{Width: 1920, Height: 1080}
	hd  = spec.Box{Width: 1280, Height: 720}
	sd  = spec.Box{Width: 854, Height: 480}
)

func TestNoPictureIsSentOverTheSizeLimit(t *testing.T) {
	for name, each := range map[string]struct {
		film, limit spec.Box
	}{
		"a very wide film":       {spec.Box{Width: 3840, Height: 1600}, hd},
		"an upright film":        {spec.Box{Width: 1080, Height: 1920}, hd},
		"an odd limit":           {uhd, spec.Box{Width: 1279, Height: 719}},
		"a limit under any size": {uhd, spec.Box{Width: 100, Height: 100}},
		"a wide limit":           {uhd, spec.Box{Width: 1920, Height: 800}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			seedWorker(t, pool)
			title, versions, _ := seedSizes(t, pool, each.film)
			got, err := explainService(pool).Simulate(context.Background(),
				Request{TitleID: title, Versions: versions, Device: h2644KClient(), MaxPicture: each.limit})
			if err != nil || got.Delivery == nil {
				t.Fatalf("Play: %+v, %v", got, err)
			}
			sent := got.Delivery.Picture
			if sent.Width < 2 || sent.Height < 2 || sent.Width > each.limit.Width || sent.Height > each.limit.Height || sent.Width%2+sent.Height%2 != 0 {
				t.Fatalf("picture sent = %dx%d under %dx%d", sent.Width, sent.Height, each.limit.Width, each.limit.Height)
			}
		})
	}
}

func TestPictureLimitIsGivenWhereTheLimitChangedWhatIsSent(t *testing.T) {
	for name, each := range map[string]struct {
		sizes  []spec.Box
		limit  spec.Box
		worker bool
		sent   int // index into sizes of the version sent
		why    bool
	}{
		"a larger version passed over for a file that fits": {[]spec.Box{uhd, fhd}, fhd, true, 1, true},
		"converted smaller":                                {[]spec.Box{uhd}, hd, true, 0, true},
		"a film inside the limit":                          {[]spec.Box{fhd}, uhd, true, 0, false},
		"below HD, the larger version is converted":        {[]spec.Box{sd, fhd}, hd, true, 1, true},
		"below HD, no machine converts the larger version": {[]spec.Box{sd, fhd}, hd, false, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			if each.worker {
				seedWorker(t, pool)
			}
			title, versions, ids := seedSizes(t, pool, each.sizes...)
			started, err := explainService(pool).Start(context.Background(), seedViewer(t, pool),
				Request{TitleID: title, Versions: versions, Device: h2644KClient(), MaxPicture: each.limit})
			if err != nil {
				t.Fatal(err)
			}
			if started.VersionID != ids[each.sent] {
				t.Errorf("version sent = %dx%d %s, want version %d", started.Picture.Width, started.Picture.Height, started.Delivery, each.sent)
			}
			if started.Picture.Width > each.limit.Width || started.Picture.Height > each.limit.Height {
				t.Errorf("picture sent = %dx%d", started.Picture.Width, started.Picture.Height)
			}
			if slices.Contains(started.Why, "picture-limit") != each.why {
				t.Errorf("why = %v, want picture-limit %v", started.Why, each.why)
			}
		})
	}
}

func TestARefusedPlayNamesTheLimitsWithoutWhichItPlays(t *testing.T) {
	const slow, fast, capped = 20_000_000, 500_000, 2_000_000
	size, cap, both := []string{"maxPicture"}, []string{"maxBitrate"}, []string{"maxPicture", "maxBitrate"}
	for name, each := range map[string]struct {
		sizes   []spec.Box
		peaks   []int
		limit   spec.Box
		maxBits int64
		asked   int // 1 + index into sizes of the version asked for, 0 for none
		refusal Refusal
		without []string
	}{
		"the size alone":                     {[]spec.Box{fhd}, []int{fast}, hd, 0, 0, PictureLimitNotMet, size},
		"the data cap alone":                 {[]spec.Box{fhd}, []int{slow}, fhd, capped, 0, "", cap},
		"both":                               {[]spec.Box{fhd}, []int{slow}, hd, capped, 0, "", both},
		"either alone":                       {[]spec.Box{hd, fhd}, []int{slow, fast}, hd, capped, 0, PictureLimitNotMet, size},
		"the version asked for, not another": {[]spec.Box{hd, fhd}, []int{slow, fast}, hd, capped, 1, "", cap},
		"neither":                            {[]spec.Box{fhd}, []int{fast}, fhd, 0, 0, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			title, versions, ids := seedSizes(t, pool, each.sizes...)
			for i, peak := range each.peaks {
				setCopyPeak(t, pool, ids[i], peak)
			}
			device := h2644KClient()
			device.Delivery = []string{"file"}
			if each.without == nil {
				device.File.Containers = []string{"webm"}
			}
			request := Request{TitleID: title, Versions: versions, Device: device, MaxPicture: each.limit, MaxBitrate: each.maxBits}
			if each.asked > 0 {
				request.VersionID = ids[each.asked-1]
			}
			_, err := explainService(pool).Start(context.Background(), seedViewer(t, pool), request)
			var refusal Refusal
			if !errors.As(err, &refusal) {
				t.Fatalf("Play: %v, want a refusal", err)
			}
			if each.refusal != "" && refusal != each.refusal {
				t.Errorf("refusal = %s, want %s", refusal, each.refusal)
			}
			if each.refusal == "" && refusal == PictureLimitNotMet {
				t.Errorf("refusal = %s, want the reason Play gives without a size limit", refusal)
			}
			var limit LimitRefusal
			errors.As(err, &limit)
			if !slices.Equal(limit.PlaysWithout, each.without) {
				t.Errorf("playsWithout = %v, want %v", limit.PlaysWithout, each.without)
			}
		})
	}
}

func TestAChosenRenditionIsNeverShrunkToFit(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	title, versions, _ := seedSizes(t, pool, fhd)
	original := originalRenditionID
	request := Request{TitleID: title, Versions: versions, Device: h2644KClient(), RenditionID: &original, MaxPicture: hd}
	who := seedViewer(t, pool)

	_, err := explainService(pool).Start(context.Background(), who, request)
	var limit LimitRefusal
	if !errors.Is(err, PictureLimitNotMet) || errors.As(err, &limit) {
		t.Fatalf("Play of the film's own picture over the limit: %v, want a bare %s", err, PictureLimitNotMet)
	}
	request.MaxPicture = fhd
	started, err := explainService(pool).Start(context.Background(), who, request)
	if err != nil || started.Picture.Width != 1920 {
		t.Fatalf("Play of the film's own picture inside the limit: %dx%d, %v", started.Picture.Width, started.Picture.Height, err)
	}
}

func TestAReadyPreparedCopyThatFitsGoesBeforeALiveHDRConversion(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	seedWorker(t, pool)
	picture := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: "smpte2084", LengthMs: seededLengthMs}
	title, versions := seedFilm(t, pool, picture, englishStereo)
	if _, err := pool.Exec(ctx, `UPDATE readings SET container = 'mkv'`); err != nil {
		t.Fatal(err)
	}
	versions = versionsOf(t, pool, title, 1)
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	_, length, measured, _, err := collection.PictureLength(ctx, pool, versions[0].ID, copies[0].Reading.Picture, versions[0].LengthMs)
	if err != nil {
		t.Fatal(err)
	}
	rendition, ok := transcode.PreparedSpec(versions[0].ID, copies[0], length, measured)
	if !ok {
		t.Fatal("no rendition is prepared of this film")
	}
	request := Request{TitleID: title, Versions: versions, Device: hdr4KClient(), MaxPicture: fhd}
	live, err := explainService(pool).Simulate(ctx, request)
	if err != nil || live.Delivery == nil || live.Delivery.Picture.Shown == "sdr" {
		t.Fatalf("with nothing prepared: %+v, %v, want a live HDR conversion", live.Delivery, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, 's', 0, $2, $2, now(), now())`, rendition.Hash(), spec.EncodedLayout(length).Count()); err != nil {
		t.Fatal(err)
	}
	got, err := explainService(pool).Simulate(ctx, request)
	if err != nil || got.Delivery == nil || got.Delivery.Way != "prepared" {
		t.Fatalf("with a ready prepared copy: %+v, %v, want it", got.Delivery, err)
	}
}

// A copy that fits the box plans its fallback re-encode inside the box too.
func TestAFallbackFromACopyStaysInsideTheSizeLimit(t *testing.T) {
	pool := ownPlaybackPool(t)
	seedWorker(t, pool)
	picture := seededPicture
	picture.Width, picture.Height = 1918, 801
	title, _ := seedFilm(t, pool, picture, englishStereo)
	// The browser can't open Matroska, so the picture is copied into HLS.
	if _, err := pool.Exec(context.Background(), `UPDATE readings SET container = 'mkv'`); err != nil {
		t.Fatal(err)
	}
	box := spec.Box{Width: 1918, Height: 801}
	if _, err := explainService(pool).Start(context.Background(), seedViewer(t, pool),
		Request{TitleID: title, Versions: versionsOf(t, pool, title, 1), Device: mp4Browser(), MaxPicture: box}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT plan FROM playbacks`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	fallbacks := 0
	for name, stream := range plan.Streams {
		if stream.Fallback == nil {
			continue
		}
		fallbacks++
		if made := stream.Fallback.Spec; made.Width > box.Width || made.Height > box.Height {
			t.Errorf("stream %s falls back to %dx%d, want inside %dx%d", name, made.Width, made.Height, box.Width, box.Height)
		}
	}
	if fallbacks == 0 {
		t.Fatalf("no fallback planned: %s", raw)
	}
}
