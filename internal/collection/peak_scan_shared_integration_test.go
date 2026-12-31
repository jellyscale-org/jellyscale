//go:build integration

package collection

import (
	"context"
	"errors"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

func TestClaimPeakScanForSourceRespectsPlayAskedAndDiskOnly(t *testing.T) {
	ctx := context.Background()
	film := peakFilm(t, ".mkv")

	t.Run("unasked S3 copy is never claimed eagerly", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakReadNonDisk(t, pool, film, "film.mkv")
		var sourceID string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM media_sources WHERE reading_id = $1::uuid LIMIT 1`, reading).Scan(&sourceID); err != nil {
			t.Fatal(err)
		}
		job, err := ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, false)
		if err != nil || job != nil {
			t.Fatalf("expected nil claim for unasked non-disk copy, got job=%v err=%v", job, err)
		}
		// Once a Play queues the scan, ClaimPeakScanForSource claims it.
		scanAsked(t, pool, reading)
		job, err = ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, false)
		if err != nil || job == nil {
			t.Fatalf("expected Play-asked claim, got job=%v err=%v", job, err)
		}
		if job.job.eager {
			t.Fatal("Play-asked scan must not be marked eager")
		}
		// Second worker cannot double-claim.
		other, err := ClaimPeakScanForSource(ctx, pool, "worker-b", sourceID, reader.Locations[0].Name, false)
		if err != nil || other != nil {
			t.Fatalf("expected already-leased scan to return nil, got %v %v", other, err)
		}
		// Store fault leaves the scan eligible without concluding it.
		job.Finish(ctx, media.Peak{}, store.ErrFailed)
		stored := storedPeakOf(t, pool, reading)
		if stored.Reason != nil || stored.Worker != nil || stored.Attempts != 0 {
			t.Fatalf("store fault must not count or conclude Play-asked scan: %s", stored)
		}
	})

	t.Run("disk copy claims eagerly, GiveBack removes eager marker, Finish updates exact peak", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakRead(t, pool, film, "film.mkv")
		var sourceID string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM media_sources WHERE reading_id = $1::uuid LIMIT 1`, reading).Scan(&sourceID); err != nil {
			t.Fatal(err)
		}
		job, err := ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, true)
		if err != nil || job == nil {
			t.Fatalf("expected eager disk claim, got job=%v err=%v", job, err)
		}
		if !job.job.eager {
			t.Fatal("expected eager=true on unasked disk claim")
		}
		job.GiveBack(ctx)
		if stored := storedPeakOf(t, pool, reading); stored.Scan {
			t.Fatalf("GiveBack on unupgraded eager scan must delete row, got %s", stored)
		}

		// Re-claim and commit exact peak.
		job, err = ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, true)
		if err != nil || job == nil {
			t.Fatalf("expected second eager disk claim, got job=%v err=%v", job, err)
		}
		obj, err := reader.films("films").Stat(ctx, "film.mkv")
		if err != nil {
			t.Fatal(err)
		}
		peak, err := library.ScanPeak(ctx, reader.films("films"), obj, job.Picture())
		if err != nil {
			t.Fatal(err)
		}
		job.Finish(ctx, peak, nil)
		stored := storedPeakOf(t, pool, reading)
		if stored.Exact == nil || !*stored.Exact || stored.Scan {
			t.Fatalf("expected exact peak with scan cleared, got %s", stored)
		}
	})

	t.Run("eager ErrNoPeak concludes with eager:no-peak", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakRead(t, pool, film, "film.mkv")
		var sourceID string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM media_sources WHERE reading_id = $1::uuid LIMIT 1`, reading).Scan(&sourceID); err != nil {
			t.Fatal(err)
		}
		job, err := ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, true)
		if err != nil || job == nil {
			t.Fatalf("expected eager disk claim, got job=%v err=%v", job, err)
		}
		job.Finish(ctx, media.Peak{}, library.ErrNoPeak)
		stored := storedPeakOf(t, pool, reading)
		if stored.Reason == nil || *stored.Reason != "eager:no-peak" {
			t.Fatalf("expected reason eager:no-peak, got %s", stored)
		}
	})

	t.Run("contended peak_scans row locked by Reader is never double-claimed or clobbered", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakRead(t, pool, film, "film.mkv")
		scanAsked(t, pool, reading)
		var sourceID string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM media_sources WHERE reading_id = $1::uuid LIMIT 1`, reading).Scan(&sourceID); err != nil {
			t.Fatal(err)
		}
		// Hold FOR UPDATE on peak_scans only (matching Reader.claimScan).
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var lockedID string
		if err := tx.QueryRow(ctx, `UPDATE peak_scans SET worker = 'worker-a', attempts = 1, lease_expires_at = clock_timestamp() + interval '1 minute'
			WHERE id = $1::uuid RETURNING id::text`, reading).Scan(&lockedID); err != nil {
			t.Fatal(err)
		}
		// Concurrent ClaimPeakScanForSource with same worker ID must return nil, nil.
		got, err := ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, true)
		if err != nil || got != nil {
			t.Fatalf("contended peak_scans row must not be claimed: job=%v err=%v", got, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		stored := storedPeakOf(t, pool, reading)
		if stored.Worker == nil || *stored.Worker != "worker-a" || stored.Reason != nil || stored.Attempts != 1 {
			t.Fatalf("Reader lease was clobbered: %s", stored)
		}
	})

	t.Run("Finish with canceled context gives back killed ffprobe without burning attempt", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakRead(t, pool, film, "film.mkv")
		scanAsked(t, pool, reading)
		var sourceID string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM media_sources WHERE reading_id = $1::uuid LIMIT 1`, reading).Scan(&sourceID); err != nil {
			t.Fatal(err)
		}
		job, err := ClaimPeakScanForSource(ctx, pool, "worker-a", sourceID, reader.Locations[0].Name, false)
		if err != nil || job == nil {
			t.Fatalf("expected Play-asked claim, got job=%v err=%v", job, err)
		}
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		job.Finish(canceledCtx, media.Peak{}, errors.New("ffprobe: signal: killed: "))
		stored := storedPeakOf(t, pool, reading)
		if stored.Attempts != 0 || stored.Worker != nil || stored.Reason != nil {
			t.Fatalf("canceled Finish must restore attempt and release lease, got %s", stored)
		}
	})
}
