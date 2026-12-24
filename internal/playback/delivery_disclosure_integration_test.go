//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/media"
	"jellyscale/internal/people"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

type disclosureEnv struct {
	pool     *pgxpool.Pool
	api      *httptest.Server
	playback *playbacks.Service
	logs     *syncLogBuffer
	deviceID string
	token    string
	otherTok string
}

func newDisclosureEnv(t *testing.T) *disclosureEnv {
	t.Helper()
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	parsedURL, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	parsedURL.Path = "/" + database.Name
	pool, err := dbtest.OpenDSN(ctx, parsedURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, cores, locked, output_version, memory_budget, scratch_budget)
		VALUES ('worker-1', 'worker', '', 8, 64, false, $1, 1099511627776, 1099511627776)`, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}

	logs := &syncLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	segments := store.NewPosix(t.TempDir())
	service := &playbacks.Service{
		Pool:    pool,
		Silence: time.Minute,
		Log:     logger,
		Making:  &transcode.Jobs{Pool: pool, Segments: segments},
	}
	peopleSvc, err := people.New(pool, people.Settings{
		Identity:      config.Identity{Issuer: "https://id.example.test", ClientID: "jellyscale"},
		PublicAddress: "https://example.test",
		SealKey:       make([]byte, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := contract.New(&contract.Dependencies{
		DB:       pool,
		Playback: service,
		People:   peopleSvc,
		Log:      logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler.Ready()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)

	seedDevice := func() (string, string) {
		accountID, profileID, deviceID := uuid.NewString(), uuid.NewString(), uuid.NewString()
		secret := strings.ReplaceAll(uuid.NewString(), "-", "") + strings.Repeat("a", 11)
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO accounts (id, issuer, subject, name, email, state) VALUES ($1::uuid, 'https://id.example.test', $2, 'Viewer', 'viewer@example.test', 'active')`, []any{accountID, accountID}},
			{`INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, 'Viewer')`, []any{profileID, accountID}},
			{`INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name)
				VALUES ($1::uuid, $2::uuid, $3::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', sha256($4::bytea), 'Test TV')`, []any{deviceID, accountID, profileID, secret}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		return deviceID, secret
	}
	deviceID, token := seedDevice()
	_, otherTok := seedDevice()
	return &disclosureEnv{
		pool:     pool,
		api:      api,
		playback: service,
		logs:     logs,
		deviceID: deviceID,
		token:    token,
		otherTok: otherTok,
	}
}

func (e *disclosureEnv) do(t *testing.T, method, path, token string, body any) (int, http.Header, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.api.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, raw
}

func (e *disclosureEnv) seedFilm(t *testing.T, titleName string, picture media.Picture) string {
	t.Helper()
	ctx := context.Background()
	const lengthMs = 600_000
	const ticksPerMs = 10_000
	stereo := media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Default: true}
	reading, err := json.Marshal(media.Reading{Picture: &picture, Tracks: []media.Track{stereo}})
	if err != nil {
		t.Fatal(err)
	}
	var keyframes []int64
	for tick := int64(0); tick < lengthMs*ticksPerMs; tick += 2000 * ticksPerMs {
		keyframes = append(keyframes, tick)
	}
	itemID, copyID, readingID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO items (id, kind, name, name_key) VALUES ($1, 'film', $2, 'film|' || lower($2) || '|2024|')`, itemID, titleName); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `WITH read AS (INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token,
				track_list_id, state, keyframe_state, container, length_ms, start_ms, tracks, chapters, keyframes, video_end, reader,
				peak_bps, video_peak_bps, init_bytes, peak_exact)
			VALUES ($3, 'video', $3::uuid::text, 'f', $2, 'etag', $4, 'read', 'read', 'mp4', $5, 0, $6, '[]', $7, $8, 1,
				8000000, 7000000, 1000, true))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key, state,
			reading_id, checked_token, seen_token)
		VALUES ($2, $1, 'private-location', 'private-folder/' || $2::uuid::text || '.mp4', 'etag', 600000000, $3::uuid::text, '', 'present',
			$3, 'etag', 'etag')`,
		itemID, copyID, readingID, uuid.NewString(), lengthMs, reading, keyframes, lengthMs*ticksPerMs); err != nil {
		t.Fatal(err)
	}
	return itemID
}

func (e *disclosureEnv) startCopyPlayback(t *testing.T, titleName string, picture media.Picture, ranges []string, dvProfiles []int) (string, string, playbacks.How) {
	t.Helper()
	titleID := e.seedFilm(t, titleName, picture)
	device := map[string]any{
		"delivery": []string{"hls"},
		"video": []map[string]any{{
			"codec":               picture.Codec,
			"profiles":            []string{"main", "main-10"},
			"maxLevel":            153,
			"maxWidth":            3840,
			"maxHeight":           2160,
			"maxFrameRate":        60,
			"interlaced":          false,
			"ranges":              ranges,
			"dolbyVisionProfiles": dvProfiles,
		}},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
	status, _, raw := e.do(t, "POST", "/api/v1/playbacks", e.token, map[string]any{"titleId": titleID, "device": device})
	if status != http.StatusCreated {
		t.Fatalf("startPlayback %s: %d %s", titleName, status, raw)
	}
	var started struct {
		ID   string        `json:"id"`
		Link string        `json:"link"`
		How  playbacks.How `json:"how"`
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(started.Link, "/")
	secret := parts[len(parts)-2]
	return started.ID, secret, started.How
}

func (e *disclosureEnv) triggerIndexFallback(t *testing.T, secret string) {
	t.Helper()
	ctx := context.Background()
	link, err := e.playback.OpenLink(ctx, secret)
	if err != nil {
		t.Fatalf("OpenLink before fallback: %v", err)
	}
	stream := link.Plan.Streams["p"]
	if stream.Fallback == nil {
		t.Fatal("planned copy stream has no fallback spec")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE readings SET keyframe_state = 'none', dropped_keyframes = keyframes, keyframes = '{}' WHERE id = $1::uuid`, stream.ReadingID); err != nil {
		t.Fatal(err)
	}
	// Pre-store the copy's init and segment 0 so Segment serves immediately
	// while exercising cut -> recordFallback -> WatchFirst -> logFallback.
	for _, key := range []string{"segments/" + stream.Hash + "/init.mp4", "segments/" + stream.Hash + "/0.mp4"} {
		if err := e.playback.Making.Segments.Put(ctx, key, strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
	}
	link, err = e.playback.OpenLink(ctx, secret)
	if err != nil {
		t.Fatalf("OpenLink after index drop: %v", err)
	}
	seg, err := e.playback.Segment(ctx, link, "p", "0")
	if err != nil {
		t.Fatalf("Segment after index drop: %v", err)
	}
	seg.Close()
	// A second segment ask on a fresh link (simulating another stream replica)
	// must not double-increment delivery_revision.
	link2, err := e.playback.OpenLink(ctx, secret)
	if err != nil {
		t.Fatalf("second OpenLink after fallback: %v", err)
	}
	if link2.DeliveryRevision != 1 {
		t.Errorf("second OpenLink DeliveryRevision=%d, want 1", link2.DeliveryRevision)
	}
	seg2, err := e.playback.Segment(ctx, link2, "p", "0")
	if err != nil {
		t.Fatalf("second Segment after index drop: %v", err)
	}
	seg2.Close()
}

func TestFallbackDisclosesAccurateStateAcrossReportDeliveryAndExplain(t *testing.T) {
	uhd := func(hdr10Plus bool, dv *media.DolbyVision) media.Picture {
		return media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, Transfer: spec.PQ, LengthMs: 600_000,
			HDR10Plus: hdr10Plus, DolbyVision: dv,
		}
	}

	cases := []struct {
		name            string
		title           string
		picture         media.Picture
		ranges          []string
		dvProfiles      []int
		wantPlannedPres string
		wantAfterPres   string
		wantAfterHDR    string
		wantAfterShown  string
		wantAfterWidth  int
		wantAfterHeight int
		wantLost        []string
	}{
		{
			name:            "HDR10+ copy fallback clears full-preservation",
			title:           "Plus Fallback",
			picture:         uhd(true, nil),
			ranges:          []string{"hdr10", "hdr10-plus"},
			wantPlannedPres: "full-preservation",
			wantAfterPres:   "base-layer-preservation",
			wantAfterHDR:    "hdr10-plus", wantAfterShown: "hdr10",
			wantAfterWidth: 1920, wantAfterHeight: 1080,
			wantLost: []string{"hdr10-plus", "resolution"},
		},
		{
			name:            "DV 8.1 copy fallback clears full-preservation",
			title:           "DV81 Fallback",
			picture:         uhd(false, &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1}),
			ranges:          []string{"hdr10", "dolby-vision"},
			dvProfiles:      []int{8},
			wantPlannedPres: "full-preservation",
			wantAfterPres:   "base-layer-preservation",
			wantAfterHDR:    "dolby-vision", wantAfterShown: "hdr10",
			wantAfterWidth: 1920, wantAfterHeight: 1080,
			wantLost: []string{"dolby-vision-rpu", "resolution"},
		},
		{
			name:            "DV 7 copy fallback clears EL and RPU",
			title:           "DV7 Fallback",
			picture:         uhd(false, &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6}),
			ranges:          []string{"hdr10", "dolby-vision"},
			dvProfiles:      []int{7},
			wantPlannedPres: "full-preservation",
			wantAfterPres:   "base-layer-preservation",
			wantAfterHDR:    "dolby-vision", wantAfterShown: "hdr10",
			wantAfterWidth: 1920, wantAfterHeight: 1080,
			wantLost: []string{"dolby-vision-el", "dolby-vision-rpu", "resolution"},
		},
		{
			name:            "UHD HDR10 copy fallback updates resolution and keeps full-preservation",
			title:           "HDR10 Fallback",
			picture:         uhd(false, nil),
			ranges:          []string{"hdr10"},
			wantPlannedPres: "full-preservation",
			wantAfterPres:   "full-preservation",
			wantAfterHDR:    "hdr10", wantAfterShown: "hdr10",
			wantAfterWidth: 1920, wantAfterHeight: 1080,
			wantLost: []string{"resolution"},
		},
	}

	env := newDisclosureEnv(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playbackID, secret, plannedHow := env.startCopyPlayback(t, tc.title, tc.picture, tc.ranges, tc.dvProfiles)
			if plannedHow.Picture.RangePreservation != tc.wantPlannedPres {
				t.Fatalf("planned rangePreservation=%q, want %q", plannedHow.Picture.RangePreservation, tc.wantPlannedPres)
			}

			// Before fallback: no header on reportPlayback, revision 0 and planned how on GET /delivery.
			status, headers, raw := env.do(t, "POST", "/api/v1/playbacks/"+playbackID+"/reports", env.token, map[string]any{"positionMs": 1000, "paused": false})
			if status != http.StatusNoContent {
				t.Fatalf("report before fallback: %d %s", status, raw)
			}
			if got := headers.Get("Jellyscale-Delivery-Revision"); got != "" {
				t.Errorf("Jellyscale-Delivery-Revision before fallback=%q, want absent", got)
			}
			status, headers, raw = env.do(t, "GET", "/api/v1/playbacks/"+playbackID+"/delivery", env.token, nil)
			if status != http.StatusOK {
				t.Fatalf("delivery before fallback: %d %s", status, raw)
			}
			if cc := headers.Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Cache-Control=%q, want no-store", cc)
			}
			var before playbacks.PlaybackDelivery
			if err := json.Unmarshal(raw, &before); err != nil {
				t.Fatal(err)
			}
			if before.Revision != 0 || !reflect.DeepEqual(before.How, plannedHow) {
				t.Errorf("delivery before fallback=%+v, want revision 0 and %+v", before, plannedHow)
			}

			// Trigger fallback.
			env.triggerIndexFallback(t, secret)

			// Header stays present on every report after fallback while status stays 204.
			for i := range 2 {
				status, headers, raw = env.do(t, "POST", "/api/v1/playbacks/"+playbackID+"/reports", env.token, map[string]any{"positionMs": 2000 + i*1000, "paused": false})
				if status != http.StatusNoContent {
					t.Fatalf("report %d after fallback: %d %s", i, status, raw)
				}
				if got := headers.Get("Jellyscale-Delivery-Revision"); got != "1" {
					t.Errorf("report %d after fallback Jellyscale-Delivery-Revision=%q, want 1", i, got)
				}
			}

			// GET /delivery returns the updated how in Play's exact shape.
			status, _, raw = env.do(t, "GET", "/api/v1/playbacks/"+playbackID+"/delivery", env.token, nil)
			if status != http.StatusOK {
				t.Fatalf("delivery after fallback: %d %s", status, raw)
			}
			var after playbacks.PlaybackDelivery
			if err := json.Unmarshal(raw, &after); err != nil {
				t.Fatal(err)
			}
			if after.Revision != 1 {
				t.Errorf("delivery revision=%d, want 1", after.Revision)
			}
			pic := after.How.Picture
			if pic.Sent != "re-encoded" || pic.Width != tc.wantAfterWidth || pic.Height != tc.wantAfterHeight ||
				pic.HDR != tc.wantAfterHDR || pic.Shown != tc.wantAfterShown || pic.RangePreservation != tc.wantAfterPres {
				t.Errorf("delivery after fallback picture=%+v, want re-encoded %dx%d %s/%s %s",
					pic, tc.wantAfterWidth, tc.wantAfterHeight, tc.wantAfterHDR, tc.wantAfterShown, tc.wantAfterPres)
			}
			if !slices.Contains(after.How.Why, "fallback-re-encoded") {
				t.Errorf("delivery after fallback why=%v missing fallback-re-encoded", after.How.Why)
			}

			// Operator warning log names playback ID, reason, and lost properties on its own line.
			var line string
			for _, candidate := range strings.Split(env.logs.String(), "\n") {
				if strings.Contains(candidate, playbackID) && strings.Contains(candidate, "keyframe-index-wrong") {
					line = candidate
					break
				}
			}
			if line == "" {
				t.Fatalf("logs missing fallback warning for playback %s: %s", playbackID, env.logs.String())
			}
			for _, lost := range tc.wantLost {
				if !strings.Contains(line, lost) {
					t.Errorf("fallback warning line missing lost property %q: %s", lost, line)
				}
			}

			// Operator playback explain surfaces the fallback and delivered state.
			explained, err := playbacks.KeptExplanations(context.Background(), env.pool, tc.title)
			if err != nil || len(explained) != 1 {
				t.Fatalf("KeptExplanations(%q)=%d (%v), want 1", tc.title, len(explained), err)
			}
			if explained[0].Fallback == nil {
				t.Fatalf("explain missing fallback: %+v", explained[0])
			}
			if explained[0].Fallback.Revision != 1 || explained[0].Fallback.Reason != "keyframe-index-wrong" ||
				!reflect.DeepEqual(explained[0].Fallback.Lost, tc.wantLost) {
				t.Errorf("explain fallback=%+v, want revision 1, keyframe-index-wrong, lost %v", explained[0].Fallback, tc.wantLost)
			}
			if !reflect.DeepEqual(explained[0].Fallback.Delivered, &after.How) {
				t.Errorf("explain fallback delivered=%+v, want %+v", explained[0].Fallback.Delivered, after.How)
			}
		})
	}
}

func TestDeliveryRevisionIncrementsAndEnforcesOwnershipAndEnd(t *testing.T) {
	env := newDisclosureEnv(t)
	picture := media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: spec.PQ, HDR10Plus: true, LengthMs: 600_000,
	}
	playbackID, secret, _ := env.startCopyPlayback(t, "Second Change", picture, []string{"hdr10", "hdr10-plus"}, nil)
	env.triggerIndexFallback(t, secret)

	// Record a further delivery change (for example, tone-mapped SDR + converted sound).
	secondHow := playbacks.How{
		As: "converted",
		Picture: playbacks.HowPicture{
			Sent: "re-encoded", Codec: "h264", Width: 1920, Height: 1080,
			HDR: "hdr10-plus", Shown: "sdr", RangePreservation: "range-conversion",
			FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160,
		},
		Sound:     playbacks.HowSound{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
		Container: playbacks.HowPart{Sent: "converted"},
		Why:       []string{"container-not-played", "fallback-re-encoded", "fewer-lines", "standard-range"},
	}
	rev, err := env.playback.RecordDeliveryChange(context.Background(), playbackID, "tone-map-fallback", []string{"hdr10-plus", "hdr", "resolution"}, secondHow)
	if err != nil || rev != 2 {
		t.Fatalf("RecordDeliveryChange=(%d, %v), want (2, nil)", rev, err)
	}

	// Report carries revision 2 while staying 204.
	status, headers, raw := env.do(t, "POST", "/api/v1/playbacks/"+playbackID+"/reports", env.token, map[string]any{"positionMs": 3000, "paused": false})
	if status != http.StatusNoContent || headers.Get("Jellyscale-Delivery-Revision") != "2" {
		t.Fatalf("report after second change: %d rev=%q %s", status, headers.Get("Jellyscale-Delivery-Revision"), raw)
	}
	status, _, raw = env.do(t, "GET", "/api/v1/playbacks/"+playbackID+"/delivery", env.token, nil)
	if status != http.StatusOK {
		t.Fatalf("delivery after second change: %d %s", status, raw)
	}
	var got playbacks.PlaybackDelivery
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || !reflect.DeepEqual(got.How, secondHow) {
		t.Errorf("delivery=%+v, want revision 2 and %+v", got, secondHow)
	}

	// Auth and scoping checks never leak or interrupt playback.
	for _, check := range []struct {
		name       string
		path       string
		token      string
		wantStatus int
		wantReason string
	}{
		{"unauthenticated", "/api/v1/playbacks/" + playbackID + "/delivery", "", http.StatusUnauthorized, "not-signed-in"},
		{"other viewer device", "/api/v1/playbacks/" + playbackID + "/delivery", env.otherTok, http.StatusGone, "playback-ended"},
		{"unknown playback id", "/api/v1/playbacks/" + uuid.NewString() + "/delivery", env.token, http.StatusGone, "playback-ended"},
		{"malformed playback id", "/api/v1/playbacks/not-a-uuid/delivery", env.token, http.StatusGone, "playback-ended"},
	} {
		t.Run(check.name, func(t *testing.T) {
			status, _, raw := env.do(t, "GET", check.path, check.token, nil)
			if status != check.wantStatus || !strings.Contains(string(raw), check.wantReason) {
				t.Errorf("%s: got %d %s, want %d %s", check.name, status, raw, check.wantStatus, check.wantReason)
			}
		})
	}

	// Failed/rejected delivery reads leave playback running.
	status, headers, raw = env.do(t, "POST", "/api/v1/playbacks/"+playbackID+"/reports", env.token, map[string]any{"positionMs": 4000, "paused": false})
	if status != http.StatusNoContent || headers.Get("Jellyscale-Delivery-Revision") != "2" {
		t.Fatalf("report after rejected delivery reads: %d rev=%q %s", status, headers.Get("Jellyscale-Delivery-Revision"), raw)
	}

	// Ended playback returns 410 playback-ended.
	status, _, raw = env.do(t, "DELETE", "/api/v1/playbacks/"+playbackID, env.token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("endPlayback: %d %s", status, raw)
	}
	status, _, raw = env.do(t, "GET", "/api/v1/playbacks/"+playbackID+"/delivery", env.token, nil)
	if status != http.StatusGone || !strings.Contains(string(raw), "playback-ended") {
		t.Errorf("delivery after end: %d %s, want 410 playback-ended", status, raw)
	}
}

func TestPictureFallbackRecordsAndMergesAfterEarlierNonPictureChange(t *testing.T) {
	env := newDisclosureEnv(t)
	picture := media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: spec.PQ, HDR10Plus: true, LengthMs: 600_000,
	}
	playbackID, secret, plannedHow := env.startCopyPlayback(t, "Audio First", picture, []string{"hdr10", "hdr10-plus"}, nil)

	// Record an earlier non-picture change (for example, an audio change).
	audioFirst := plannedHow
	audioFirst.Sound = playbacks.HowSound{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2}
	audioFirst.Why = append(slices.Clone(plannedHow.Why), "sound-not-played")
	rev, err := env.playback.RecordDeliveryChange(context.Background(), playbackID, "audio-changed", []string{"audio-format"}, audioFirst)
	if err != nil || rev != 1 {
		t.Fatalf("RecordDeliveryChange=(%d, %v), want (1, nil)", rev, err)
	}

	// Trigger the copy fallback afterwards: it must still record (incrementing to 2),
	// keep the prior audio reason/lost entry, and order picture reasons before sound reasons.
	ctx := context.Background()
	link, err := env.playback.OpenLink(ctx, secret)
	if err != nil {
		t.Fatalf("OpenLink before fallback: %v", err)
	}
	if link.DeliveryRevision != 1 || link.FallbackRecorded {
		t.Fatalf("OpenLink state=%+v, want revision 1 and FallbackRecorded=false", link)
	}
	stream := link.Plan.Streams["p"]
	if _, err := env.pool.Exec(ctx, `UPDATE readings SET keyframe_state = 'none', dropped_keyframes = keyframes, keyframes = '{}' WHERE id = $1::uuid`, stream.ReadingID); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"segments/" + stream.Hash + "/init.mp4", "segments/" + stream.Hash + "/0.mp4"} {
		if err := env.playback.Making.Segments.Put(ctx, key, strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
	}
	seg, err := env.playback.Segment(ctx, link, "p", "0")
	if err != nil {
		t.Fatalf("Segment after index drop: %v", err)
	}
	seg.Close()

	// A second ask must be idempotent and keep revision at 2.
	link2, err := env.playback.OpenLink(ctx, secret)
	if err != nil {
		t.Fatalf("second OpenLink: %v", err)
	}
	if link2.DeliveryRevision != 2 || !link2.FallbackRecorded {
		t.Errorf("second OpenLink state=(rev=%d, recorded=%v), want (2, true)", link2.DeliveryRevision, link2.FallbackRecorded)
	}
	seg2, err := env.playback.Segment(ctx, link2, "p", "0")
	if err != nil {
		t.Fatalf("second Segment: %v", err)
	}
	seg2.Close()

	status, headers, raw := env.do(t, "POST", "/api/v1/playbacks/"+playbackID+"/reports", env.token, map[string]any{"positionMs": 2000, "paused": false})
	if status != http.StatusNoContent || headers.Get("Jellyscale-Delivery-Revision") != "2" {
		t.Fatalf("report after merged fallback: %d rev=%q %s", status, headers.Get("Jellyscale-Delivery-Revision"), raw)
	}
	status, _, raw = env.do(t, "GET", "/api/v1/playbacks/"+playbackID+"/delivery", env.token, nil)
	if status != http.StatusOK {
		t.Fatalf("delivery after merged fallback: %d %s", status, raw)
	}
	var got playbacks.PlaybackDelivery
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || got.How.Picture.HDR != "hdr10-plus" || got.How.Picture.Shown != "hdr10" ||
		got.How.Picture.RangePreservation != "base-layer-preservation" || got.How.Picture.Width != 1920 {
		t.Errorf("merged delivery=%+v, want revision 2, hdr10-plus/hdr10 base-layer-preservation 1920px", got)
	}
	fbIdx := slices.Index(got.How.Why, "fallback-re-encoded")
	sndIdx := slices.Index(got.How.Why, "sound-not-played")
	if fbIdx < 0 || sndIdx < 0 || fbIdx >= sndIdx {
		t.Errorf("why=%v, want fallback-re-encoded before sound-not-played", got.How.Why)
	}
	explained, err := playbacks.KeptExplanations(ctx, env.pool, "Audio First")
	if err != nil || len(explained) != 1 || explained[0].Fallback == nil {
		t.Fatalf("KeptExplanations=%+v (%v)", explained, err)
	}
	for _, wantLost := range []string{"audio-format", "hdr10-plus", "resolution"} {
		if !slices.Contains(explained[0].Fallback.Lost, wantLost) {
			t.Errorf("explain lost=%v missing %q", explained[0].Fallback.Lost, wantLost)
		}
	}
}
