//go:build integration

package contract_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

// The size limit of the request reaches Play's choice, and a refusal it stands
// behind says so in its body.
func TestPlayHoldsTheRequestedPictureSize(t *testing.T) {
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
	api, err := contract.New(&contract.Dependencies{DB: pool, People: peopleService, PublicAddress: "https://media.example.test",
		Playback: &playback.Service{Pool: pool, Silence: playback.Silence, Making: &transcode.Jobs{Pool: pool, SegmentsURI: "made"}}})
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

	account := one(`INSERT INTO accounts (issuer, subject, name) VALUES ('https://id.example.test', 'viewer', 'Viewer') RETURNING id::text`)
	profile := one(`INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Viewer', false) RETURNING id::text`, account)
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{'v'}, 32))
	hash := sha256.Sum256([]byte(token))
	exec(`INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3)`, account, profile, hash[:])

	film := one(`INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, added_order, created)
		VALUES (gen_random_uuid(), 'film', 'wide', 2025, 'wide', 'wide', 'W', 1, 1) RETURNING id::text`)
	shape := unconvertedShapes()["hevc4k"]
	tracks, err := json.Marshal(object{"picture": shape.picture, "tracks": shape.sounds})
	if err != nil {
		t.Fatal(err)
	}
	source, read := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, state, size, content_identity)
		VALUES ($1::uuid, $2::uuid, 'films', 'wide.mp4', 'wide', 'wide', 'wide', 'present', 1000, '')`, source, film)
	exec(`INSERT INTO readings (id, kind, media_source_id, state, token, tracks, chapters, length_ms, container, start_ms, keyframe_state, keyframes, video_end)
		VALUES ($1::uuid, 'video', $2::uuid, 'read', 'wide', $3::jsonb, '[]', 8000, 'mp4', 0, 'read', '{0,20000000,40000000,60000000}', 80000000)`,
		read, source, tracks)
	exec(`UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, source, read)

	video := []object{{"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "ranges": []string{"sdr", "hdr10"}}}
	device := object{"delivery": []string{"file", "hls"}, "file": object{"containers": []string{"mp4"}, "choosesAudio": true},
		"video": video, "audio": []object{{"codec": "aac", "maxChannels": 8}},
		"hls": object{"video": video, "audio": []object{{"codec": "aac", "maxChannels": 8}}}}
	play := func(width, height int) *httptest.ResponseRecorder {
		t.Helper()
		encoded, err := json.Marshal(object{"titleId": film, "device": device, "maxPicture": object{"width": width, "height": height}})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "https://media.example.test/api/v1/playbacks", bytes.NewReader(encoded))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		api.ServeHTTP(recorder, request)
		return recorder
	}

	// With no worker nothing can be converted, and the file is over the box.
	refused := play(1280, 720)
	var refusal struct {
		Reason, Action string
		PlaysWithout   []string
	}
	if err := json.Unmarshal(refused.Body.Bytes(), &refusal); err != nil {
		t.Fatal(err)
	}
	if refused.Code != http.StatusUnprocessableEntity || refusal.Reason != "picture-limit-not-met" ||
		refusal.Action != "choose-another" || !slices.Equal(refusal.PlaysWithout, []string{"maxPicture"}) {
		t.Fatalf("no worker: %d %s", refused.Code, refused.Body)
	}

	exec(`INSERT INTO transcode_nodes (id, roles, store, cores, output_version, memory_budget, scratch_budget)
		VALUES ('worker', 'worker', 'made', 64, $1, 1099511627776, 1099511627776)`, spec.OutputVersion)
	played := play(1280, 720)
	var answer struct {
		How struct {
			Picture struct{ Width, Height int }
			Why     []string
		}
	}
	if err := json.Unmarshal(played.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	picture := answer.How.Picture
	if played.Code != http.StatusCreated || picture.Width != 1280 || picture.Height != 720 || !slices.Contains(answer.How.Why, "picture-limit") {
		t.Fatalf("converted: %d %s", played.Code, played.Body)
	}
}
