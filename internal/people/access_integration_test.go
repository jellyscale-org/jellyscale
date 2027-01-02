//go:build integration

package people

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"jellyscale/internal/config"
	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

func TestNewAccountsSeeNothingAndAccountApproval(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	service, err := New(pool, Settings{
		Identity:              config.Identity{Issuer: "https://id.example.test", ClientID: "jellyscale"},
		PublicAddress:         "https://media.example.test",
		ClientSecret:          "secret",
		SealKey:               bytes.Repeat([]byte{0x11}, 32),
		NewAccountsSeeNothing: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	issued, err := service.issueCode(ctx, Pending{
		App:       "android-mobile",
		Challenge: "challenge-1",
		State:     "state-1",
	}, signedIn{subject: "newcomer-1", name: "Newcomer", groups: []string{}, refreshToken: "rt-1"}, 1, 2)
	if err != nil || issued.Code == "" {
		t.Fatalf("issueCode: %+v, %v", issued, err)
	}

	var accountID, profileID string
	var approved bool
	if err := pool.QueryRow(ctx, `SELECT id::text, approved FROM accounts WHERE subject = 'newcomer-1'`).Scan(&accountID, &approved); err != nil {
		t.Fatal(err)
	}
	if approved {
		t.Fatalf("new account created with NewAccountsSeeNothing=true has approved=true, want false")
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM profiles WHERE account_id = $1::uuid`, accountID).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	credHash := sha256.Sum256([]byte("newcomer-cred"))
	var deviceID string
	if err := pool.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3) RETURNING id::text`,
		accountID, profileID, credHash[:]).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := DevicePlaybackAllowed(ctx, pool, deviceID, profileID); err != nil || allowed {
		t.Fatalf("DevicePlaybackAllowed(unapproved) = %v, %v; want false", allowed, err)
	}
	if _, err := ApproveAccount(ctx, pool, accountID); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := DevicePlaybackAllowed(ctx, pool, deviceID, profileID); err != nil || !allowed {
		t.Fatalf("DevicePlaybackAllowed(approved) = %v, %v; want true", allowed, err)
	}
	if _, err := UnapproveAccount(ctx, pool, accountID); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := DevicePlaybackAllowed(ctx, pool, deviceID, profileID); err != nil || allowed {
		t.Fatalf("DevicePlaybackAllowed(unapproved again) = %v, %v; want false", allowed, err)
	}
}

func TestOperatorAutoApprovedUnderNewAccountsSeeNothing(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	service, err := New(pool, Settings{
		Identity: config.Identity{
			Issuer:    "https://id.example.test",
			ClientID:  "jellyscale",
			Operators: []string{"op-sub"},
		},
		PublicAddress:         "https://media.example.test",
		ClientSecret:          "secret",
		SealKey:               bytes.Repeat([]byte{0x22}, 32),
		NewAccountsSeeNothing: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := service.issueCode(ctx, Pending{
		App:       "android-mobile",
		Challenge: "challenge-op",
		State:     "state-op",
	}, signedIn{subject: "op-sub", name: "Operator", groups: []string{}, refreshToken: "rt-op"}, 1, 2); err != nil {
		t.Fatalf("issueCode(operator): %v", err)
	}
	var approved bool
	if err := pool.QueryRow(ctx, `SELECT approved FROM accounts WHERE subject = 'op-sub'`).Scan(&approved); err != nil {
		t.Fatal(err)
	}
	if !approved {
		t.Fatalf("operator account started with approved=false under NewAccountsSeeNothing=true")
	}
}
