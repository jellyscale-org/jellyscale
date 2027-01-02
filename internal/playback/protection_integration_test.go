//go:build integration

package playback

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
	"testing"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/people"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

func TestPlaybackAccessChangedAndDevicePlaying(t *testing.T) {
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
	service := &Service{Pool: pool, Silence: Silence}

	var accountID, parentID, kidsID, deviceID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, pin_hash)
		VALUES ('https://id.example.test', 'playback-pin-sub', 'Parent', '$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaGhhc2hoYXNo')
		RETURNING id::text`).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Parent', false) RETURNING id::text`, accountID).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name, limited) VALUES ($1::uuid, 'Kids', true) RETURNING id::text`, accountID).Scan(&kidsID); err != nil {
		t.Fatal(err)
	}
	credHash := sha256.Sum256([]byte("device-cred-1"))
	if err := pool.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3)
		RETURNING id::text`, accountID, parentID, credHash[:]).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	const titleID = "11111111-1111-1111-1111-111111111111"
	const versionID = "22222222-2222-2222-2222-222222222222"
	const secret = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	linkHash := sha256.Sum256([]byte(secret))
	plan, _ := json.Marshal(Plan{Revision: planRevision, Delivery: "file"})

	var playbackID string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, paused)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, 0, 1000, 1000, false)
		RETURNING id::text`, linkHash[:], deviceID, parentID, titleID, versionID, plan).Scan(&playbackID); err != nil {
		t.Fatal(err)
	}

	playing, err := DevicePlaying(ctx, pool, deviceID)
	if err != nil || !playing {
		t.Fatalf("DevicePlaying (unpaused) = %v, %v; want true, nil", playing, err)
	}
	if _, err := service.OpenLink(ctx, secret); err != nil {
		t.Fatalf("OpenLink (allowed): %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE playbacks SET paused = true WHERE id = $1::uuid`, playbackID); err != nil {
		t.Fatal(err)
	}
	playing, err = DevicePlaying(ctx, pool, deviceID)
	if err != nil || playing {
		t.Fatalf("DevicePlaying (paused) = %v, %v; want false, nil", playing, err)
	}

	if _, err := pool.Exec(ctx, `UPDATE devices SET pin_required = true WHERE id = $1::uuid`, deviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.OpenLink(ctx, secret); !errors.Is(err, Ended) {
		t.Fatalf("OpenLink (pin_required) = %v, want Ended", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE devices SET pin_required = false, profile_id = $2::uuid WHERE id = $1::uuid`, deviceID, kidsID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.OpenLink(ctx, secret); !errors.Is(err, Ended) {
		t.Fatalf("OpenLink (limited profile) = %v, want Ended", err)
	}

	if err := EndForDevice(ctx, pool, deviceID, AccessChanged); err != nil {
		t.Fatalf("EndForDevice: %v", err)
	}
	if _, err := service.Report(ctx, deviceID, playbackID, 2000, false); !errors.Is(err, AccessChanged) {
		t.Fatalf("Report after EndForDevice = %v, want AccessChanged", err)
	}
	if allowed, _, err := people.DevicePlaybackAllowed(ctx, pool, deviceID, parentID); err != nil || allowed {
		t.Fatalf("DevicePlaybackAllowed(parent on limited) = %v, %v; want false, nil", allowed, err)
	}
}
