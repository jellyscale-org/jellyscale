//go:build integration

package collection_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/testenv/servertest"
)

type capturedUpgradeRows struct {
	Items []struct {
		ID      string `json:"id"`
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Year    *int   `json:"year"`
		NameKey string `json:"nameKey"`
		Created int64  `json:"created"`
	} `json:"items"`
	MediaSources []struct {
		ID              string `json:"id"`
		ItemID          string `json:"itemId"`
		Location        string `json:"location"`
		StoreKey        string `json:"storeKey"`
		Size            int64  `json:"size"`
		ObjectEtag      string `json:"objectEtag"`
		ContentIdentity string `json:"contentIdentity"`
		ReadKey         string `json:"readKey"`
		State           string `json:"state"`
		ReadingID       string `json:"readingId"`
		CheckedToken    string `json:"checkedToken"`
		SeenToken       string `json:"seenToken"`
		NextIndex       int    `json:"nextIndex"`
		Seen            bool   `json:"seen"`
	} `json:"mediaSources"`
	Readings []struct {
		ID              string          `json:"id"`
		Kind            string          `json:"kind"`
		ContentIdentity string          `json:"contentIdentity"`
		Fingerprint     string          `json:"fingerprint"`
		MediaSourceID   string          `json:"mediaSourceId"`
		Token           string          `json:"token"`
		TrackListID     string          `json:"trackListId"`
		State           string          `json:"state"`
		KeyframeState   *string         `json:"keyframeState"`
		CueState        *string         `json:"cueState"`
		Reader          int             `json:"reader"`
		ClaimedReader   int             `json:"claimedReader"`
		Container       *string         `json:"container"`
		LengthMs        *int64          `json:"lengthMs"`
		StartMs         *int64          `json:"startMs"`
		Tracks          json.RawMessage `json:"tracks"`
		Chapters        json.RawMessage `json:"chapters"`
		Keyframes       []int64         `json:"keyframes"`
		VideoEnd        *int64          `json:"videoEnd"`
		ImageCues       json.RawMessage `json:"imageCues"`
	} `json:"readings"`
	SideFiles []struct {
		MediaSourceID string `json:"mediaSourceId"`
		Key           string `json:"key"`
		PartnerKey    string `json:"partnerKey"`
		ReadingID     string `json:"readingId"`
		CheckedToken  string `json:"checkedToken"`
		SeenToken     string `json:"seenToken"`
		Numbers       []int  `json:"numbers"`
	} `json:"sideFiles"`
}

func TestUpgradeConvertsStoredReadingNamesAndPreservesIdentities(t *testing.T) {
	ctx := context.Background()
	fixtureDir := filepath.Join("testdata", "upgrade")
	rawRows, err := os.ReadFile(filepath.Join(fixtureDir, "old_shape_rows.json"))
	if err != nil {
		t.Fatal(err)
	}
	var captured capturedUpgradeRows
	if err := json.Unmarshal(rawRows, &captured); err != nil {
		t.Fatal(err)
	}

	// Start with an empty disposable database and bring it to schema revision 8
	// (the last revision before reading names changed).
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	settings := db.Settings{
		Host: host, Port: port, Name: database.Name,
		User: database.User, Password: database.Password, TLS: "disable",
	}
	rawPool, err := pgxpool.New(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		database.User, database.Password, host, port, database.Name))
	if err != nil {
		t.Fatal(err)
	}
	defer rawPool.Close()

	migrationsDir := filepath.Join("..", "db", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatal(err)
	}
	var preUpgrade []string
	var migration0009 string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		if strings.HasPrefix(name, "0009_") {
			migration0009 = filepath.Join(migrationsDir, name)
			continue
		}
		if name < "0009_" {
			preUpgrade = append(preUpgrade, filepath.Join(migrationsDir, name))
		}
	}
	slices.Sort(preUpgrade)
	if len(preUpgrade) != 8 || migration0009 == "" {
		t.Fatalf("found %d pre-upgrade migrations and 0009=%q", len(preUpgrade), migration0009)
	}
	for i, path := range preUpgrade {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawPool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
		if _, err := rawPool.Exec(ctx, "UPDATE public.jellyscale_schema SET revision = $1", i+1); err != nil {
			t.Fatal(err)
		}
	}

	// Insert the real pre-change rows captured from the previous reader.
	for _, item := range captured.Items {
		if _, err := rawPool.Exec(ctx, `INSERT INTO items (id, kind, name, year, name_key, created)
			VALUES ($1::uuid, $2, $3, $4, $5, $6)`,
			item.ID, item.Kind, item.Name, item.Year, item.NameKey, item.Created); err != nil {
			t.Fatalf("insert item %s: %v", item.Name, err)
		}
	}
	for _, src := range captured.MediaSources {
		if _, err := rawPool.Exec(ctx, `INSERT INTO media_sources
			(id, item_id, location, store_key, size, object_etag, content_identity, read_key, state, seen_token, next_index, seen)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			src.ID, src.ItemID, src.Location, src.StoreKey, src.Size, src.ObjectEtag,
			src.ContentIdentity, src.ReadKey, src.State, src.SeenToken, src.NextIndex, src.Seen); err != nil {
			t.Fatalf("insert media_source %s: %v", src.StoreKey, err)
		}
	}
	for _, r := range captured.Readings {
		var chapters any
		if len(r.Chapters) > 0 && string(r.Chapters) != "null" {
			chapters = string(r.Chapters)
		}
		var cues any
		if len(r.ImageCues) > 0 && string(r.ImageCues) != "null" {
			cues = string(r.ImageCues)
		}
		if _, err := rawPool.Exec(ctx, `INSERT INTO readings
			(id, kind, content_identity, fingerprint, media_source_id, token, track_list_id, state,
			 keyframe_state, cue_state, reader, claimed_reader, container, length_ms, start_ms,
			 tracks, chapters, keyframes, video_end, image_cues)
			VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7::uuid, $8,
			        $9, $10, $11, $12, $13, $14, $15,
			        $16::jsonb, $17::jsonb, $18, $19, $20::jsonb)`,
			r.ID, r.Kind, r.ContentIdentity, r.Fingerprint, r.MediaSourceID, r.Token, r.TrackListID, r.State,
			r.KeyframeState, r.CueState, r.Reader, r.ClaimedReader, r.Container, r.LengthMs, r.StartMs,
			string(r.Tracks), chapters, r.Keyframes, r.VideoEnd, cues); err != nil {
			t.Fatalf("insert reading %s: %v", r.ID, err)
		}
	}
	for _, src := range captured.MediaSources {
		if _, err := rawPool.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = $3 WHERE id = $1::uuid`,
			src.ID, src.ReadingID, src.CheckedToken); err != nil {
			t.Fatalf("link media_source %s: %v", src.StoreKey, err)
		}
	}
	for _, sf := range captured.SideFiles {
		if _, err := rawPool.Exec(ctx, `INSERT INTO side_files
			(media_source_id, key, partner_key, reading_id, checked_token, seen_token, numbers)
			VALUES ($1::uuid, $2, $3, $4::uuid, $5, $6, $7)`,
			sf.MediaSourceID, sf.Key, sf.PartnerKey, sf.ReadingID, sf.CheckedToken, sf.SeenToken, sf.Numbers); err != nil {
			t.Fatalf("insert side_file %s: %v", sf.Key, err)
		}
	}
	rawPool.Close()

	// Run the real production migrator (db.Open) to apply 0009.
	pool, err := db.Open(ctx, settings)
	if err != nil {
		t.Fatalf("db.Open (applying 0009): %v", err)
	}
	defer pool.Close()

	// Check schema revision, minimum_revision, and dropped legacy column/alias.
	var revision, minimum int
	if err := pool.QueryRow(ctx, "SELECT revision, minimum_revision FROM public.jellyscale_schema").Scan(&revision, &minimum); err != nil {
		t.Fatal(err)
	}
	if revision < 9 || minimum < 9 {
		t.Fatalf("jellyscale_schema = (revision %d, minimum %d), want both >= 9", revision, minimum)
	}
	var hasPrimaryImageKey, hasViewStreams bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'items' AND column_name = 'primary_image_key')`).Scan(&hasPrimaryImageKey); err != nil {
		t.Fatal(err)
	}
	if hasPrimaryImageKey {
		t.Error("items.primary_image_key still exists after 0009")
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'checked_sources' AND column_name = 'streams')`).Scan(&hasViewStreams); err != nil {
		t.Fatal(err)
	}
	if hasViewStreams {
		t.Error("checked_sources.streams alias still exists after 0009")
	}

	// Snapshot migrated JSONB and verify idempotency by running 0009 a second time.
	migratedTracks := map[string]string{}
	migratedChapters := map[string]*string{}
	snapshot := func() (map[string]string, map[string]*string) {
		tracks := map[string]string{}
		chapters := map[string]*string{}
		rows, err := pool.Query(ctx, "SELECT id::text, tracks::text, chapters::text FROM readings")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, tr string
			var ch *string
			if err := rows.Scan(&id, &tr, &ch); err != nil {
				t.Fatal(err)
			}
			tracks[id] = tr
			chapters[id] = ch
		}
		return tracks, chapters
	}
	// The languages are converted by the code a starting role runs.
	if err := collection.FillTrackLanguages(ctx, pool); err != nil {
		t.Fatal(err)
	}
	migratedTracks, migratedChapters = snapshot()

	sql0009, err := os.ReadFile(migration0009)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql0009)); err != nil {
		t.Fatalf("second run of 0009 failed: %v", err)
	}
	afterSecondTracks, afterSecondChapters := snapshot()
	for id, before := range migratedTracks {
		if afterSecondTracks[id] != before {
			t.Errorf("reading %s tracks changed on second 0009 run:\nbefore: %s\nafter:  %s", id, before, afterSecondTracks[id])
		}
		if (migratedChapters[id] == nil) != (afterSecondChapters[id] == nil) ||
			(migratedChapters[id] != nil && *migratedChapters[id] != *afterSecondChapters[id]) {
			t.Errorf("reading %s chapters changed on second 0009 run", id)
		}
	}

	// Verify all title, reading, track_list_id and side_files.numbers identities survived unchanged,
	// and no stored row contains any legacy key or value.
	forbiddenTokens := []string{
		`"Type"`, `"VideoRange"`, `"VideoRangeType"`, `"VideoDoViTitle"`, `"DisplayTitle"`,
		`"IsDefault"`, `"IsForced"`, `"IsHearingImpaired"`, `"IsAudioDescription"`, `"IsCommentary"`,
		`"IsBeside"`, `"IsExternal"`, `"IsInterlaced"`, `"IsTextSubtitleStream"`, `"IsImageSubtitleStream"`,
		`"SupportsExternalStream"`, `"AverageFrameRate"`, `"ReferenceFrameRate"`, `"DurationTicks"`,
		`"ColorTransfer"`, `"DvProfile"`, `"DvLevel"`, `"DvVersionMajor"`, `"DvBlSignalCompatibilityId"`,
		`"Hdr10PlusPresentFlag"`, `"Path"`, `"SubPath"`, `"FileETag"`, `"SubETag"`, `"FileSize"`, `"SubSize"`,
		`"Fingerprint"`, `"PairPosition"`, `"Unreadable"`, `"PGSSUB"`, `"DVDSUB"`, `"DVBSUB"`,
		`"StartMs"`, `"Name"`,
	}
	for _, r := range captured.Readings {
		var trackListID string
		if err := pool.QueryRow(ctx, "SELECT track_list_id::text FROM readings WHERE id = $1::uuid", r.ID).Scan(&trackListID); err != nil {
			t.Fatalf("reading %s missing: %v", r.ID, err)
		}
		if trackListID != r.TrackListID {
			t.Errorf("reading %s track_list_id = %s, want %s", r.ID, trackListID, r.TrackListID)
		}
		for _, tok := range forbiddenTokens {
			if strings.Contains(migratedTracks[r.ID], tok) {
				t.Errorf("migrated reading %s tracks still contains %s: %s", r.ID, tok, migratedTracks[r.ID])
			}
			if migratedChapters[r.ID] != nil && strings.Contains(*migratedChapters[r.ID], tok) {
				t.Errorf("migrated reading %s chapters still contains %s: %s", r.ID, tok, *migratedChapters[r.ID])
			}
		}
		var rawMap map[string]any
		if err := json.Unmarshal([]byte(migratedTracks[r.ID]), &rawMap); err != nil {
			t.Fatal(err)
		}
		if r.Kind != "video" {
			if _, hasPicture := rawMap["picture"]; hasPicture {
				t.Errorf("beside reading %s still has picture key: %s", r.ID, migratedTracks[r.ID])
			}
		}
		if _, ok := rawMap["tracks"].([]any); !ok {
			t.Errorf("reading %s tracks is not a JSON array: %s", r.ID, migratedTracks[r.ID])
		}
		if _, ok := rawMap["attachments"].([]any); !ok {
			t.Errorf("reading %s attachments is not a JSON array: %s", r.ID, migratedTracks[r.ID])
		}
	}

	// Verify Collection's Versions and LookUpTrack read the migrated rows in jellyscale's words.
	var visionItemID, markedItemID, visionSourceID, markedSourceID string
	var visionReadingID, forcedSrtReadingID, sdhSrtReadingID, idxReadingID, markedReadingID string
	for _, item := range captured.Items {
		switch item.Name {
		case "Vision":
			visionItemID = item.ID
		case "Marked":
			markedItemID = item.ID
		}
	}
	for _, src := range captured.MediaSources {
		switch src.StoreKey {
		case "Vision (2001).mkv":
			visionSourceID, visionReadingID = src.ID, src.ReadingID
		case "Marked (2001).mkv":
			markedSourceID, markedReadingID = src.ID, src.ReadingID
		}
	}
	for _, sf := range captured.SideFiles {
		switch sf.Key {
		case "Vision (2001).en.forced.srt":
			forcedSrtReadingID = sf.ReadingID
		case "Vision (2001).fr.sdh.srt":
			sdhSrtReadingID = sf.ReadingID
		case "Vision (2001).idx":
			idxReadingID = sf.ReadingID
		}
	}

	versions, err := collection.Versions(ctx, pool, visionItemID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("Versions(Vision): len=%d err=%v", len(versions), err)
	}
	v := versions[0]
	if v.ID != visionReadingID || v.State != "read" {
		t.Fatalf("Vision version id=%s state=%s", v.ID, v.State)
	}
	if v.Picture.Codec != "hevc" || v.Picture.Width != 640 || v.Picture.Height != 360 || v.Picture.HDR != "dolby-vision" {
		t.Errorf("Vision picture = %+v, want hevc 640x360 dolby-vision", v.Picture)
	}
	if len(v.Chapters) != 3 || v.Chapters[0].StartMs != 0 || v.Chapters[0].Name == nil || *v.Chapters[0].Name != "Opening" ||
		v.Chapters[1].StartMs != 700 || v.Chapters[1].Name != nil ||
		v.Chapters[2].StartMs != 1500 || v.Chapters[2].Name == nil || *v.Chapters[2].Name != "Ending" {
		t.Errorf("Vision chapters = %+v", v.Chapters)
	}
	var trackSummary []string
	for _, tr := range v.Tracks {
		trackSummary = append(trackSummary, fmt.Sprintf("%s|%s|%s|img=%v|beside=%v", tr.Kind, tr.Codec, tr.Language, tr.Image, tr.Beside))
		foundTrack, err := collection.LookUpTrack(ctx, pool, visionItemID, tr.ID)
		if err != nil || foundTrack != tr {
			t.Errorf("LookUpTrack(%s) = (%+v, %v), want %+v", tr.ID, foundTrack, err, tr)
		}
	}
	wantTracks := []string{
		"audio|aac|eng|img=false|beside=false",
		"audio|ac3|fra|img=false|beside=false",
		"subtitle|hdmv_pgs_subtitle|spa|img=true|beside=false",
		"subtitle|subrip|eng|img=false|beside=true",
		"subtitle|subrip|fra|img=false|beside=true",
		"subtitle|dvd_subtitle|eng|img=true|beside=true",
		"subtitle|dvd_subtitle|deu|img=true|beside=true",
	}
	if !slices.Equal(trackSummary, wantTracks) {
		t.Errorf("Vision tracks:\n got %q\nwant %q", trackSummary, wantTracks)
	}

	// Verify library.Sources converts the migrated readings into engine MediaStreams
	// and preserves Unreadable on both embedded and beside tracks.
	sources := &library.Sources{Pool: pool, Made: "made"}
	visionSrc, ok, err := sources.Source(ctx, visionItemID, visionSourceID)
	if err != nil || !ok {
		t.Fatalf("Sources.Source(Vision): ok=%v err=%v", ok, err)
	}
	if visionSrc.Streams[0].VideoRangeType != "DOVIWithHDR10Plus" || visionSrc.Streams[0].DurationTicks != 20_000_000 {
		t.Errorf("Vision engine video = %+v", visionSrc.Streams[0])
	}
	var sawPGS, sawVobSub, sawUnreadableBeside, sawFont bool
	for _, st := range visionSrc.Streams {
		switch {
		case st.Type == "Subtitle" && st.Codec == "PGSSUB" && st.IsImage() && !st.IsExternal:
			sawPGS = true
		case st.Type == "Subtitle" && st.Codec == "DVDSUB" && st.IsImage() && st.IsExternal && st.SubPath == "Vision (2001).sub":
			sawVobSub = true
		case st.Type == "Subtitle" && st.Path == "Vision (2001).fr.sdh.srt" && st.Unreadable:
			sawUnreadableBeside = true
		case st.Type == "Attachment" && st.FileName == "Regular.ttf" && st.MimeType == "font/ttf":
			sawFont = true
		}
	}
	if !sawPGS || !sawVobSub || !sawUnreadableBeside || !sawFont {
		t.Errorf("Vision engine streams missing expected items: pgs=%v vobsub=%v unreadableBeside=%v font=%v",
			sawPGS, sawVobSub, sawUnreadableBeside, sawFont)
	}

	markedSrc, ok, err := sources.Source(ctx, markedItemID, markedSourceID)
	if err != nil || !ok {
		t.Fatalf("Sources.Source(Marked): ok=%v err=%v", ok, err)
	}
	var sawUnreadableEmbedded bool
	for _, st := range markedSrc.Streams {
		if st.Type == "Subtitle" && st.Index == 2 && st.Unreadable {
			sawUnreadableEmbedded = true
		}
	}
	if !sawUnreadableEmbedded {
		t.Errorf("Marked embedded subtitle lost unreadable mark: %+v", markedSrc.Streams)
	}

	// Copy the checked-in fixture files into a disk location with the exact
	// mtime used during capture so Posix ETag and beside fingerprints match,
	// then force the new worker to re-read Vision (2001).mkv, Vision (2001).en.forced.srt
	// and Vision (2001).idx.
	filmsDir := t.TempDir()
	fixedTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, name := range []string{
		"Vision (2001).mkv",
		"Vision (2001).en.forced.srt",
		"Vision (2001).fr.sdh.srt",
		"Vision (2001).idx",
		"Vision (2001).sub",
		"Marked (2001).mkv",
	} {
		data, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(filmsDir, name)
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dest, fixedTime, fixedTime); err != nil {
			t.Fatal(err)
		}
	}

	// The captured rows are as the current reader concluded them, but three.
	if _, err := pool.Exec(ctx, `UPDATE readings SET reader = $1, claimed_reader = $1`, collection.ReaderVersion); err != nil {
		t.Fatal(err)
	}
	rereadIDs := []string{visionReadingID, forcedSrtReadingID, idxReadingID}
	if _, err := pool.Exec(ctx, `UPDATE readings SET reader = 0, claimed_reader = 0 WHERE id = ANY($1::uuid[])`, rereadIDs); err != nil {
		t.Fatal(err)
	}

	config := servertest.ConfigFile(t, append(servertest.Settings(t, database, "127.0.0.1:0"),
		"location.films.kind = disk", "location.films.path = "+filmsDir,
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made"))
	worker := servertest.Start(t, servertest.Env(database.Password), "worker", "--config", config)
	worker.Await(t, "worker ready", servertest.Text("Ready: jellyscale worker."))

	eventually(t, "all three readings re-read by the new reader", func() (bool, string) {
		var remaining int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM readings WHERE id = ANY($1::uuid[]) AND reader = 0`, rereadIDs).Scan(&remaining); err != nil {
			return false, err.Error()
		}
		return remaining == 0, fmt.Sprintf("%d remaining", remaining)
	})

	// Assert track_list_id is unchanged AND newly read JSONB equals migrated JSONB.
	for _, id := range rereadIDs {
		var wantTrackList string
		for _, r := range captured.Readings {
			if r.ID == id {
				wantTrackList = r.TrackListID
			}
		}
		var gotTrackList, gotTracks string
		var gotChapters *string
		var tracksEqual, chaptersEqual bool
		// Strip additive timing facts (reading/picture/track startTicks and
		// picture rFrameRate) before comparing against the legacy migrated
		// snapshot, which predates those fields.
		err := pool.QueryRow(ctx, `SELECT track_list_id::text, tracks::text, chapters::text,
				(CASE WHEN jsonb_typeof(tracks->'picture') = 'object'
					THEN jsonb_set(tracks - 'startTicks', '{picture}', (tracks->'picture') - 'rFrameRate' - 'startTicks')
					ELSE tracks - 'startTicks'
				END) #- '{tracks}' || jsonb_build_object('tracks', COALESCE((
					SELECT jsonb_agg(elem - 'startTicks' ORDER BY ord)
					FROM jsonb_array_elements(tracks->'tracks') WITH ORDINALITY AS t(elem, ord)
				), '[]'::jsonb)) = $2::jsonb,
				chapters IS NOT DISTINCT FROM $3::jsonb
			FROM readings WHERE id = $1::uuid`,
			id, migratedTracks[id], migratedChapters[id]).Scan(&gotTrackList, &gotTracks, &gotChapters, &tracksEqual, &chaptersEqual)
		if err != nil {
			t.Fatal(err)
		}
		if gotTrackList != wantTrackList {
			t.Errorf("reading %s track_list_id changed on re-read: got %s, want %s", id, gotTrackList, wantTrackList)
		}
		if !tracksEqual {
			t.Errorf("reading %s re-read tracks JSON differs from migrated JSON:\nmigrated: %s\nre-read:  %s", id, migratedTracks[id], gotTracks)
		}
		if !chaptersEqual {
			t.Errorf("reading %s re-read chapters JSON differs from migrated JSON:\nmigrated: %v\nre-read:  %v", id, migratedChapters[id], gotChapters)
		}
	}

	// Verify unreadable readings (not re-read) kept their unreadable marks and identities.
	for _, id := range []string{sdhSrtReadingID, markedReadingID} {
		var reading media.Reading
		if err := pool.QueryRow(ctx, "SELECT tracks FROM readings WHERE id = $1::uuid", id).Scan(&reading); err != nil {
			t.Fatal(err)
		}
		var anyUnreadable bool
		for _, tr := range reading.Tracks {
			if tr.Unreadable {
				anyUnreadable = true
			}
		}
		if !anyUnreadable {
			t.Errorf("reading %s lost unreadable flag: %+v", id, reading.Tracks)
		}
	}

	// Verify MarkUnreadable updates a beside reading's track using the new JSON keys.
	var forcedStream media.MediaStream
	for _, st := range visionSrc.Streams {
		if st.Path == "Vision (2001).en.forced.srt" {
			forcedStream = st
		}
	}
	if forcedStream.Fingerprint == "" {
		t.Fatal("could not find Vision (2001).en.forced.srt in engine streams")
	}
	if err := library.MarkUnreadable(ctx, pool, visionSrc, forcedStream.Index, forcedStream.Fingerprint); err != nil {
		t.Fatalf("MarkUnreadable(beside): %v", err)
	}
	var markedBeside bool
	if err := pool.QueryRow(ctx, `SELECT tracks->'tracks' @> '[{"unreadable": true}]' FROM readings WHERE id = $1::uuid`, forcedSrtReadingID).Scan(&markedBeside); err != nil || !markedBeside {
		t.Errorf("MarkUnreadable did not set unreadable on beside reading (marked=%v, err=%v)", markedBeside, err)
	}
}
