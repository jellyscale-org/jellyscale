//go:build integration

package contract_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

type object = map[string]any

// statementCount counts the statements a pool sends.
type statementCount struct{ atomic.Int64 }

func (count *statementCount) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	count.Add(1)
	return ctx
}

func (count *statementCount) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// shape is one version's file as it was read: its container, picture and sounds,
// and the size Play's answers name it by.
type shape struct {
	container, size string
	picture         object
	sounds          []object
}

func unconvertedShapes() map[string]shape {
	picture := func(codec, profile string, level, width, height, depth int, transfer string) object {
		return object{"index": 0, "codec": codec, "profile": profile, "level": level, "width": width, "height": height,
			"bitDepth": depth, "frameRate": 23.976, "rFrameRate": "24000/1001", "transfer": transfer, "bitrate": 20_000_000, "lengthMs": 8_000}
	}
	sound := func(index int, codec, language string) object {
		return object{"index": index, "kind": "audio", "codec": codec, "language": language, "channels": 2, "default": index == 1}
	}
	h264 := picture("h264", "High", 41, 1920, 1080, 8, "bt709")
	hevc4k := picture("hevc", "Main 10", 150, 3840, 2160, 10, "smpte2084")
	dolbyVision := picture("hevc", "Main 10", 150, 3840, 2160, 10, "smpte2084")
	dolbyVision["dolbyVision"] = object{"profile": 8, "level": 6, "compatibility": 1}
	dub := sound(1, "aac", "deu")
	dub["original"] = false
	original := sound(2, "truehd", "eng")
	original["original"] = true
	return map[string]shape{
		"h264-mp4":    {"mp4", "1080p", h264, []object{sound(1, "aac", "eng")}},
		"h264-mkv":    {"mkv", "1080p", h264, []object{sound(1, "aac", "eng")}},
		"truehd":      {"mkv", "1080p", h264, []object{sound(1, "truehd", "eng")}},
		"foreign":     {"mp4", "1080p", h264, []object{sound(1, "aac", "fra"), sound(2, "aac", "eng")}},
		"hevc4k":      {"mp4", "4k", hevc4k, []object{sound(1, "aac", "eng")}},
		"french4k":    {"mp4", "4k", hevc4k, []object{sound(1, "aac", "fra")}},
		"dv4k":        {"mkv", "4k", dolbyVision, []object{sound(1, "aac", "eng")}},
		"dv-original": {"mkv", "4k", dolbyVision, []object{dub, original}},
		"av1-4k":      {"mkv", "4k", picture("av1", "Main", 12, 3840, 2160, 10, "smpte2084"), []object{sound(1, "aac", "eng")}},
	}
}

// What an app marks a list with and what Play sends are one judgement: each
// title is asked of both, on the same device statement and hints.
func TestUnconvertedPicturesAnswerAsPlayDoes(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{Host: host, Port: port, Name: database.Name, User: database.User, Password: database.Password, TLS: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	peopleService, err := people.New(pool, people.Settings{
		Identity:      config.Identity{Issuer: "https://id.example.test", ClientID: "jellyscale"},
		PublicAddress: "https://media.example.test", ClientSecret: "secret", SealKey: bytes.Repeat([]byte{0x51}, 32),
		EndDevicePlaybacks:  func(context.Context, string, string) error { return nil },
		EndProfilePlaybacks: func(context.Context, string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	playing := &playback.Service{Pool: pool, Silence: playback.Silence, Making: &transcode.Jobs{Pool: pool, SegmentsURI: "made"}}
	api, err := contract.New(&contract.Dependencies{DB: pool, People: peopleService, PublicAddress: "https://media.example.test", Playback: playing})
	if err != nil {
		t.Fatal(err)
	}
	api.Ready()

	one := func(sql string, args ...any) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	pinHash, err := people.HashPin("1357")
	if err != nil {
		t.Fatal(err)
	}
	account := one(`INSERT INTO accounts (issuer, subject, name, pin_hash) VALUES ('https://id.example.test', 'marks', 'Parent', $1) RETURNING id::text`, pinHash)
	parent := one(`INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Parent', false) RETURNING id::text`, account)
	child := one(`INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Child', true) RETURNING id::text`, account)
	bearer := func(profile string, tag byte) string {
		raw := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{tag}, 32))
		hash := sha256.Sum256([]byte(raw))
		exec(`INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
			VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3)`, account, profile, hash[:])
		return raw
	}
	tokens := map[string]string{"parent": bearer(parent, 'p'), "child": bearer(child, 'c')}

	call := func(path, token string, body object) *httptest.ResponseRecorder {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "https://media.example.test"+path, bytes.NewReader(encoded))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		api.ServeHTTP(recorder, request)
		return recorder
	}

	shapes := unconvertedShapes()
	sizes := map[string]string{} // a version's id to its size
	ids := map[string]string{}   // a title's name here to its id
	order := 0
	title := func(name, kind string) string {
		order++
		id := one(`INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, added_order, created)
			VALUES (gen_random_uuid(), $1::text, $2::text, 2025, $2::text, $2::text, 'A', $3::bigint, $3::bigint) RETURNING id::text`, kind, name, order)
		ids[name] = id
		return id
	}
	// version adds one file to a title, read unless state says otherwise.
	version := func(name, of, state string) {
		file, read := shapes[of], uuid.NewString()
		source, token := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity)
			VALUES ($1::uuid, $2::uuid, 'films', $3, $4, $4, $4, 'present', 1000, '')`, source, ids[name], token+"."+file.container, token)
		tracks, err := json.Marshal(object{"picture": file.picture, "tracks": file.sounds})
		if err != nil {
			t.Fatal(err)
		}
		// Keyframes every two seconds, which a copy is cut at.
		exec(`INSERT INTO readings (id, kind, media_source_id, state, token, tracks, chapters, length_ms, container, start_ms, keyframe_state, keyframes, video_end)
			VALUES ($1::uuid, 'video', $2::uuid, $3, $4, $5::jsonb, '[]', 8000, $6, 0, 'read', '{0,20000000,40000000,60000000}', 80000000)`,
			read, source, state, token, tracks, file.container)
		exec(`UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, source, read)
		sizes[read] = file.size
	}
	film := func(name string, of ...string) {
		title(name, "film")
		for _, each := range of {
			version(name, each, "read")
		}
	}
	film("as it is", "h264-mp4")
	film("repackaged", "h264-mkv")
	film("sound converted", "truehd")
	film("converted only", "av1-4k")
	film("Dolby Vision", "dv4k")
	film("4k the screen cannot decode", "av1-4k", "h264-mkv")
	film("several versions", "h264-mkv", "hevc4k")
	film("another sound by default", "foreign")
	film("the better one lacks the language", "french4k", "h264-mp4")
	film("partly approved", "h264-mp4")
	film("not approved", "h264-mp4")
	film("a marked original the file cannot play", "dv-original")
	title("unreadable beside a new copy", "film")
	version("unreadable beside a new copy", "h264-mp4", "failed")
	title("unreadable", "film")
	version("unreadable", "h264-mp4", "failed")
	title("still being checked", "film")
	version("still being checked", "h264-mp4", "waiting")
	film("converted only beside a new copy", "av1-4k")
	film("file gone", "h264-mp4")
	film("4k file gone", "hevc4k", "h264-mkv")

	title("a show", "show")
	season := one(`INSERT INTO items (id, kind, parent_id, name, season, created) VALUES (gen_random_uuid(), 'season', $1::uuid, 'Season 1', 1, 1) RETURNING id::text`, ids["a show"])
	for number, of := range []string{"hevc4k", "av1-4k"} {
		name := fmt.Sprintf("episode %d", number+1)
		ids[name] = one(`INSERT INTO items (id, kind, parent_id, name, episode, created) VALUES (gen_random_uuid(), 'episode', $1::uuid, $2::text, $3::integer, $3::integer) RETURNING id::text`,
			season, name, number+1)
		version(name, of, "read")
	}
	ids["no such title"] = uuid.NewString()

	// The parent approves everything but one film for the child, and only then
	// does the partly approved film get its second version.
	cookie := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("pm"), 16))
	pageKey := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("pmk"), 12)[:32])
	cookieHash, keyHash := sha256.Sum256([]byte("web sign-in\x00"+cookie)), sha256.Sum256([]byte(pageKey))
	exec(`INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash, management_until)
		VALUES ($1::uuid, $2::uuid, 'web', 'https://id.example.test', 'jellyscale', $3, $4, now() + interval '1 hour')`, account, parent, cookieHash[:], keyHash[:])
	var approved []string
	for name, id := range ids {
		if name != "not approved" && name != "no such title" && !strings.HasPrefix(name, "episode") {
			approved = append(approved, id)
		}
	}
	approval, err := json.Marshal(object{"titleIds": approved, "decision": "approve"})
	if err != nil {
		t.Fatal(err)
	}
	approve := httptest.NewRequest(http.MethodPost, "https://media.example.test/api/v1/profiles/"+child+"/approvals", bytes.NewReader(approval))
	approve.Header.Set("Content-Type", "application/json")
	approve.Header.Set("Jellyscale-Page-Key", pageKey)
	approve.Header.Set("Origin", "https://media.example.test")
	approve.Header.Set("Sec-Fetch-Site", "same-origin")
	approve.AddCookie(&http.Cookie{Name: "__Host-jellyscale", Value: cookie})
	approvals := httptest.NewRecorder()
	api.ServeHTTP(approvals, approve)
	if approvals.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", approvals.Code, approvals.Body)
	}
	version("partly approved", "hevc4k", "read")
	// Recorded as having no file, as a Play or a check leaves it.
	exec(`UPDATE media_sources SET checked_token = NULL, missing = true
		WHERE item_id = $1::uuid OR (item_id = $2::uuid AND store_key LIKE '%.mp4')`, ids["file gone"], ids["4k file gone"])
	// A copy that arrives after the approval and is still being read.
	exec(`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity)
		VALUES (gen_random_uuid(), $1::uuid, 'films', 'new.mp4', 'new', '', 'new', 'present', 1000, '')`, ids["unreadable beside a new copy"])
	exec(`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity)
		VALUES (gen_random_uuid(), $1::uuid, 'films', 'another.mp4', 'new', '', 'new', 'present', 1000, '')`, ids["converted only beside a new copy"])

	video := []object{
		{"codec": "h264", "profiles": []string{"high", "main"}, "maxLevel": 52, "maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "ranges": []string{"sdr"}},
		{"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "ranges": []string{"sdr", "hdr10"}},
	}
	devices := map[string]object{
		// Shows Dolby Vision from a file, and only HDR10 over HLS.
		"a Dolby Vision tv": {"delivery": []string{"file", "hls"}, "file": object{"containers": []string{"mp4", "mkv"}, "choosesAudio": true},
			"video": []object{video[0], {"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160,
				"maxFrameRate": 60, "ranges": []string{"sdr", "hdr10", "dolby-vision"}, "dolbyVisionProfiles": []int{8}}},
			"audio": []object{{"codec": "aac", "maxChannels": 8}},
			"hls":   object{"video": video, "audio": []object{{"codec": "aac", "maxChannels": 8}}}},
		"tv": {"delivery": []string{"file", "hls"}, "file": object{"containers": []string{"mp4", "mkv"}, "choosesAudio": true},
			"video": video, "audio": []object{{"codec": "aac", "maxChannels": 8}}},
		"browser": {"delivery": []string{"file", "hls"}, "file": object{"containers": []string{"mp4"}, "choosesAudio": false},
			"video": video, "audio": []object{{"codec": "aac", "maxChannels": 8}}},
	}

	// Each want is a title's pairs; "" is an empty set and "-" a title left out.
	const fourK, fullHD, both = "4k hdr10", "1080p sdr", "4k hdr10, 1080p sdr"
	onTV := map[string]string{
		"as it is": fullHD, "repackaged": fullHD, "sound converted": fullHD, "converted only": "",
		"Dolby Vision": fourK, "4k the screen cannot decode": "", "several versions": both,
		"another sound by default": fullHD, "the better one lacks the language": both, "partly approved": both,
		"not approved": fullHD, "unreadable": "", "still being checked": "-", "a show": "-",
		"episode 1": fourK, "episode 2": "", "no such title": "-",
		"a marked original the file cannot play": fourK, "unreadable beside a new copy": "-",
		// Play would re-encode it, whatever the copy being checked turns out to be.
		"converted only beside a new copy": "",
		// A file recorded gone is no version: Play passes over it, and with no
		// other there is nothing to answer about.
		"file gone": "-", "4k file gone": fullHD,
	}
	with := func(base map[string]string, changes map[string]string) map[string]string {
		changed := map[string]string{}
		for name, want := range base {
			changed[name] = want
		}
		for name, want := range changes {
			changed[name] = want
		}
		return changed
	}
	// The saved sound language, sent as the hint, moves a player that cannot
	// choose its sound to the version that has it, and copies a file whose
	// default sound is another.
	english := with(onTV, map[string]string{"the better one lacks the language": fullHD})
	// A server too small to re-encode the AV1 film sends its 1080p instead.
	small := with(onTV, map[string]string{"4k the screen cannot decode": fullHD})
	limits := map[string]spec.Box{"a server limited to 1080p": {Width: 1920, Height: 1080}}
	for _, scene := range []struct {
		name, device, profile, language string
		cores                           int // the one worker's; none runs where 0
		want                            map[string]string
	}{
		{"a TV", "tv", "parent", "", 64, onTV},
		{"a TV with a sound language", "tv", "parent", "eng", 64, onTV},
		// Play copies the film with the marked original, over HLS, rather than
		// send the file with the dub, so the mark is the copy's range.
		{"a Dolby Vision television", "a Dolby Vision tv", "parent", "", 64, with(onTV, map[string]string{"Dolby Vision": "4k dolby-vision"})},
		{"a browser", "browser", "parent", "", 64, onTV},
		{"a browser with a sound language", "browser", "parent", "eng", 64, english},
		{"a limited profile", "tv", "child", "", 64, with(onTV, map[string]string{
			"partly approved": fullHD, "not approved": "-", "episode 1": fourK,
			// A copy not approved for the profile is nothing it waits for.
			"unreadable beside a new copy": "",
		})},
		{"a server too small to re-encode", "tv", "parent", "", 1, small},
		{"no worker", "tv", "parent", "", 0, small},
		// Play refuses what it would have to copy, and the mark stands.
		{"a browser with no worker", "browser", "parent", "", 0, small},
		// No mark may promise a picture the server's limit keeps Play from sending.
		{"a server limited to 1080p", "tv", "parent", "", 64, with(onTV, map[string]string{
			"Dolby Vision": "", "episode 1": "", "a marked original the file cannot play": "",
			"4k the screen cannot decode": fullHD, "several versions": fullHD,
			"the better one lacks the language": fullHD, "partly approved": fullHD,
		})},
	} {
		t.Run(scene.name, func(t *testing.T) {
			playing.MaxPicture = limits[scene.name]
			reset := func() {
				exec(`DELETE FROM playbacks`)
				exec(`DELETE FROM transcode_jobs`)
				exec(`DELETE FROM transcode_nodes`)
				if scene.cores > 0 {
					exec(`INSERT INTO transcode_nodes (id, roles, store, cores, output_version, memory_budget, scratch_budget)
						VALUES ('worker', 'worker', 'made', $1, $2, 1099511627776, 1099511627776)`, scene.cores, spec.OutputVersion)
				}
			}
			hints := func(body object) object {
				body["device"] = devices[scene.device]
				if scene.language != "" {
					body["preferredAudioLanguage"] = scene.language
				}
				return body
			}
			asked := make([]string, 0, len(scene.want))
			for name := range scene.want {
				asked = append(asked, ids[name])
			}
			slices.Sort(asked)
			reset()
			recorder := call("/api/v1/unconverted-pictures", tokens[scene.profile], hints(object{"titleIds": asked}))
			if recorder.Code != http.StatusOK {
				t.Fatalf("%d %s", recorder.Code, recorder.Body)
			}
			var answer struct {
				Titles []struct {
					ID             string
					PictureFormats []struct{ Size, HDR string }
				}
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			marked := map[string]string{}
			for _, each := range answer.Titles {
				var pairs []string
				for _, pair := range each.PictureFormats {
					pairs = append(pairs, pair.Size+" "+pair.HDR)
				}
				marked[each.ID] = strings.Join(pairs, ", ")
			}
			for name, want := range scene.want {
				got, judged := marked[ids[name]]
				if !judged {
					got = "-"
				}
				if got != want {
					t.Errorf("%s: marked %q, want %q", name, got, want)
				}

				reset()
				played := call("/api/v1/playbacks", tokens[scene.profile], hints(object{"titleId": ids[name]}))
				if played.Code != http.StatusCreated {
					// Nothing is started, so nothing promises a picture: only a mark
					// that a free worker would make true may stand.
					if judged && got != "" && scene.cores > 0 {
						t.Errorf("%s: marked %q, and Play answers %d %s", name, got, played.Code, played.Body)
					}
					continue
				}
				var sent struct {
					VersionID string
					How       struct{ Picture struct{ Sent, Shown string } }
				}
				if err := json.Unmarshal(played.Body.Bytes(), &sent); err != nil {
					t.Fatal(err)
				}
				best := ""
				if sent.How.Picture.Sent == "as-it-is" {
					best = sizes[sent.VersionID] + " " + sent.How.Picture.Shown
				}
				if first, _, _ := strings.Cut(got, ", "); !judged || first != best {
					t.Errorf("%s: marked %q, and Play sends %s %q", name, got, sent.How.Picture.Sent, best)
				}
			}
		})
	}

	t.Run("a title gone since it was listed", func(t *testing.T) {
		reaches, err := playing.Unconverted(ctx, playback.Who{ProfileID: parent},
			[]playback.Request{{TitleID: uuid.NewString(), Versions: []collection.Version{{ID: uuid.NewString(), State: "read"}}}}, false)
		if err != nil || len(reaches) != 1 || reaches[0].Judged {
			t.Errorf("answered %v, %v", reaches, err)
		}
	})

	t.Run("reads as often however many titles", func(t *testing.T) {
		var reads statementCount
		config := pool.Config()
		config.ConnConfig.Tracer, config.MaxConns = &reads, 1
		counted, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(counted.Close)
		countedAPI, err := contract.New(&contract.Dependencies{DB: counted, People: peopleService, PublicAddress: "https://media.example.test",
			Playback: &playback.Service{Pool: counted, Silence: playback.Silence, Making: &transcode.Jobs{Pool: counted, SegmentsURI: "made"}}})
		if err != nil {
			t.Fatal(err)
		}
		countedAPI.Ready()
		// Each title has one version, or none of them is both to be re-encoded
		// and beside a picture sent untouched, which is judged on its own.
		one := []string{"as it is"}
		many := []string{"as it is", "repackaged", "sound converted", "converted only", "Dolby Vision",
			"another sound by default", "a marked original the file cannot play", "episode 1", "episode 2", "4k file gone"}
		for _, who := range []string{"parent", "child"} {
			for _, device := range []string{"tv", "browser"} {
				read := func(names []string) int64 {
					asked := make([]string, len(names))
					for at, name := range names {
						asked[at] = ids[name]
					}
					body, err := json.Marshal(object{"device": devices[device], "titleIds": asked})
					if err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(http.MethodPost, "https://media.example.test/api/v1/unconverted-pictures", bytes.NewReader(body))
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("Authorization", "Bearer "+tokens[who])
					recorder := httptest.NewRecorder()
					reads.Store(0)
					countedAPI.ServeHTTP(recorder, request)
					if recorder.Code != http.StatusOK || strings.Count(recorder.Body.String(), `"id"`) != len(names) {
						t.Fatalf("%d %s, want %d titles", recorder.Code, recorder.Body, len(names))
					}
					return reads.Load()
				}
				if alone, together := read(one), read(many); alone != together {
					t.Errorf("%s on %s: %d reads for one title, %d for %d", who, device, alone, together, len(many))
				}
			}
		}
	})

	t.Run("how many titles", func(t *testing.T) {
		many := func(count int) []string {
			asked := make([]string, count)
			for index := range asked {
				asked[index] = ids["as it is"]
			}
			return asked
		}
		for _, each := range []struct {
			titles []string
			status int
		}{
			{many(50), http.StatusOK},
			{many(51), http.StatusBadRequest},
			{[]string{}, http.StatusBadRequest},
			{[]string{"not an id"}, http.StatusBadRequest},
		} {
			recorder := call("/api/v1/unconverted-pictures", tokens["parent"], object{"device": devices["tv"], "titleIds": each.titles})
			if recorder.Code != each.status {
				t.Errorf("%d titles: %d %s, want %d", len(each.titles), recorder.Code, recorder.Body, each.status)
			}
			// A title asked twice is answered once.
			if each.status == http.StatusOK && strings.Count(recorder.Body.String(), ids["as it is"]) != 1 {
				t.Errorf("answered %s", recorder.Body)
			}
		}
	})
}
