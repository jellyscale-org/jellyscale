//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// A new-version worker ignores queued jobs from an older output version, skips
// queued jobs whose spec hash disagrees with Spec.Hash() while logging both
// job and worker output versions, and noWorkerError reports OtherVersionError
// carrying both the job version and live worker versions.
func TestNewWorkerSkipsOldVersionAndMismatchedJobsWithVersionLogs(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	oldVersion := playback.OutputVersion - 1
	r.addNode(t, "new-worker", 4, playback.OutputVersion)

	spec := r.costSpec(t, "sdr1080")
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	mem, scratch, err := spec.Price()
	if err != nil {
		t.Fatal(err)
	}

	var oldJobID, mismatchedJobID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, kind)
		VALUES ('old-ver-hash', $1, 'viewer-old', 0, 0, 'queued', $2, $3, $4, $5, $6) RETURNING id`,
		raw, oldVersion, spec.Cost(), mem, scratch, jobKindOf(spec)).Scan(&oldJobID); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, kind)
		VALUES ('stale-spec-hash-mismatch', $1, 'viewer-mismatch', 0, 0, 'queued', $2, $3, $4, $5, $6) RETURNING id`,
		raw, playback.OutputVersion, spec.Cost(), mem, scratch, jobKindOf(spec)).Scan(&mismatchedJobID); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	w := &Worker{Pool: r.pool, ID: "new-worker", Cores: 4, Log: log}

	if _, ok, err := w.claimIn(ctx, ""); err != nil || ok {
		t.Fatalf("claimIn = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	for _, id := range []int64{oldJobID, mismatchedJobID} {
		var state string
		var worker, errText *string
		if err := r.pool.QueryRow(ctx, `SELECT state, worker, error FROM transcode_jobs WHERE id = $1`, id).
			Scan(&state, &worker, &errText); err != nil {
			t.Fatal(err)
		}
		if state != "queued" || worker != nil || errText != nil {
			t.Errorf("job %d = (state=%q worker=%v error=%v), want untouched queued row", id, state, worker, errText)
		}
	}

	logs := buf.String()
	for _, want := range []string{
		"skipping queued transcode job whose spec hash does not match",
		`"job_output_version":` + strconv.Itoa(playback.OutputVersion),
		`"worker_output_version":` + strconv.Itoa(playback.OutputVersion),
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("worker logs missing %s:\n%s", want, logs)
		}
	}

	err = r.jobs(t).noWorkerError(ctx, oldVersion)
	if !errors.Is(err, ErrOtherVersion) {
		t.Fatalf("noWorkerError = %v, want errors.Is(ErrOtherVersion)", err)
	}
	var ov OtherVersionError
	if !errors.As(err, &ov) {
		t.Fatalf("noWorkerError = %T, want OtherVersionError", err)
	}
	if ov.JobVersion != oldVersion || !slices.Equal(ov.WorkerVersions, []int{playback.OutputVersion}) {
		t.Fatalf("OtherVersionError = %+v, want JobVersion=%d WorkerVersions=[%d]", ov, oldVersion, playback.OutputVersion)
	}

	// A crashed lockless old-version worker row must not mask OtherVersionError as ErrBusy.
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, output_version, cores, locked, seen_at)
		VALUES ('crashed-old-worker', 'worker', '', $1, 4, true, now())`, oldVersion); err != nil {
		t.Fatal(err)
	}
	err = r.jobs(t).noWorkerError(ctx, oldVersion)
	if !errors.Is(err, ErrOtherVersion) {
		t.Fatalf("noWorkerError with crashed lockless old worker = %v, want errors.Is(ErrOtherVersion)", err)
	}
}

// Independent audio specs hash AudioOutputVersion rather than OutputVersion,
// so liveJobAtID, Reserve, and place must filter by output_version to prevent a
// new-version playback from joining a stale old-version queued audio job.
func TestAudioJobLookupAndReserveDoNotJoinOtherOutputVersion(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	oldVersion := playback.OutputVersion - 1
	r.addNode(t, "new-worker", 4, playback.OutputVersion)

	audioSpec := playback.Spec{
		AudioOnly:    true,
		Item:         r.spec.Item,
		Source:       r.spec.Source,
		ETag:         r.spec.ETag,
		AudioIndex:   0,
		AudioBitrate: 128_000,
	}
	audioHash := audioSpec.Hash()
	raw, err := json.Marshal(audioSpec)
	if err != nil {
		t.Fatal(err)
	}
	mem, scratch, err := audioSpec.Price()
	if err != nil {
		t.Fatal(err)
	}

	var oldAudioJobID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, kind)
		VALUES ($1, $2, 'viewer-old-audio', 0, 0, 'queued', $3, $4, $5, $6, 'audio') RETURNING id`,
		audioHash, raw, oldVersion, audioSpec.Cost(), mem, scratch).Scan(&oldAudioJobID); err != nil {
		t.Fatal(err)
	}

	if _, live, err := liveJobAtID(ctx, r.pool, audioHash, playback.OutputVersion, 0, queueTimeout, reserveTimeout); err != nil || live {
		t.Fatalf("liveJobAtID(new version) = (live=%v, err=%v), want (false, nil)", live, err)
	}
	if id, live, err := liveJobAtID(ctx, r.pool, audioHash, oldVersion, 0, queueTimeout, reserveTimeout); err != nil || !live || id != oldAudioJobID {
		t.Fatalf("liveJobAtID(old version) = (id=%d, live=%v, err=%v), want (%d, true, nil)", id, live, err, oldAudioJobID)
	}

	j := r.jobs(t)
	adm, err := j.Reserve(ctx, Reservation{
		Spec:     audioSpec,
		Start:    0,
		UserID:   r.user,
		DeviceID: psid(1),
		Viewer:   r.viewer(psid(1)),
	}, nil)
	if err != nil {
		t.Fatalf("Reserve audio: %v", err)
	}
	if adm.Reason != "" {
		t.Fatalf("Reserve audio refused: %+v", adm)
	}
	if adm.JobID == 0 || adm.JobID == oldAudioJobID {
		t.Fatalf("Reserve audio joined old-version job %d, got JobID=%d", oldAudioJobID, adm.JobID)
	}

	placedID, created, _, err := j.place(ctx, audioSpec, audioHash, playback.OutputVersion, psid(2), 0, 0, false, false)
	if err != nil {
		t.Fatalf("place audio: %v", err)
	}
	if placedID == oldAudioJobID {
		t.Fatalf("place audio joined old-version job %d", oldAudioJobID)
	}
	if !created && placedID != adm.JobID {
		t.Fatalf("place audio returned unexpected job %d (created=%v, reserved=%d)", placedID, created, adm.JobID)
	}
}
