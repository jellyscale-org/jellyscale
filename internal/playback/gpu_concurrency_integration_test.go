//go:build integration

package playback

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

func seedUniqueViewer(t *testing.T, pool *pgxpool.Pool) Who {
	t.Helper()
	who := Who{AccountID: uuid.NewString(), ProfileID: uuid.NewString(), DeviceID: uuid.NewString()}
	credHash := sha256.Sum256([]byte(who.DeviceID))
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO accounts (id, issuer, subject, name, email, state) VALUES ($1::uuid, 'https://id.example.test', $2, 'Test Viewer', $3, 'active')`,
			[]any{who.AccountID, who.AccountID, who.AccountID + "@example.test"}},
		{`INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, 'Test Viewer')`,
			[]any{who.ProfileID, who.AccountID}},
		{`INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $4, 'Test Device')`,
			[]any{who.DeviceID, who.AccountID, who.ProfileID, credHash[:]}},
	} {
		if _, err := pool.Exec(context.Background(), stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	return who
}

func seed4KHDRFilm(t *testing.T, pool *pgxpool.Pool) (string, []collection.Version, string) {
	t.Helper()
	zero := int64(0)
	uhd := media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 150,
		Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: spec.PQ, FrameRate: 24, LengthMs: seededLengthMs,
	}
	eng := media.Track{
		Index: 1, Kind: "audio", Codec: "aac", Profile: "LC",
		Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero,
	}
	title, versions := seedFilm(t, pool, uhd, eng)
	copies, _, err := collection.Copies(context.Background(), pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}
	return title, versions, copies[0].Location
}

func seedQualifiedGPUWorker(t *testing.T, pool *pgxpool.Pool, cores float64, classCores string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO transcode_nodes
		(id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget, gpu_decode_profiles, class_cores)
		VALUES ('gpu-worker', 'worker', $1, 4, $1, now() + interval '1 hour', $2, $3, $4, '{h264,hevc10}', $5::jsonb)`,
		cores, spec.OutputVersion, int64(32)<<30, int64(64)<<30, classCores); err != nil {
		t.Fatal(err)
	}
}

func activeVideoStream(plan Plan) PlanStream {
	if plan.SeparateAudio {
		return plan.Streams[videoStream]
	}
	return plan.Streams[pictureStream]
}

func assertLiveGPUVideo(t *testing.T, label string, st PlanStream) {
	t.Helper()
	if st.Spec.Prepared || st.Spec.Encoder != spec.EncoderH264VAAPI || st.Spec.EncodeRC != spec.EncodeRCVBR ||
		!st.Spec.GPUVPPScale || !st.Spec.GPUToneMap {
		t.Fatalf("%s expected live GPU h264_vaapi VBR + scale_vaapi + tonemap_vaapi, got %+v", label, st.Spec)
	}
}

// On a single qualified VAAPI GPU worker with location prepare=1080p and no
// ready prepared renditions:
//   - Two viewers watching the same 4K HDR film at the same position share one
//     live GPU video job (and one audio job when separate-audio).
//   - Two viewers watching different 4K HDR films run two independent live GPU
//     video jobs with distinct spec hashes on that worker.
//   - A third independent 4K HDR stream exceeding the worker's 2-session (4-unit)
//     GPU encode budget refuses machines-busy when CPU capacity cannot hold it,
//     or falls back to live CPU libx264 when CPU capacity holds, never
//     over-admitting a third GPU encode.
func TestGPUConcurrencySharedIndependentAndOverBudget(t *testing.T) {
	const (
		uhd630Classes  = `{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 4}`
		capableClasses = `{"gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_rc_cbr": 1, "gpu_rc_cqp": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 4}`
	)

	modes := []struct {
		name     string
		device   func() Device
		separate bool
	}{
		{"combined", combinedAACDevice, false},
		{"separate-audio", sepAACDevice, true},
	}

	for _, mode := range modes {
		t.Run(mode.name+"/shared-same-film-and-position", func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			filmA, versionsA, loc := seed4KHDRFilm(t, pool)
			seedQualifiedGPUWorker(t, pool, 3.4, uhd630Classes)

			service := explainService(pool)
			service.Prepare = []string{loc}
			service.Making = &transcode.Jobs{Pool: pool}
			viewer1 := seedUniqueViewer(t, pool)
			viewer2 := seedUniqueViewer(t, pool)

			startPos := int64(0)
			s1, err := service.Start(ctx, viewer1, Request{TitleID: filmA, Versions: versionsA, StartMs: &startPos, Device: mode.device()})
			if err != nil {
				t.Fatalf("viewer 1 Play failed: %v", err)
			}
			s2, err := service.Start(ctx, viewer2, Request{TitleID: filmA, Versions: versionsA, StartMs: &startPos, Device: mode.device()})
			if err != nil {
				t.Fatalf("viewer 2 Play failed: %v", err)
			}
			if s1.ID == s2.ID {
				t.Fatalf("expected distinct playback IDs, both got %s", s1.ID)
			}

			p1 := readPlanFor(t, pool, s1.ID)
			p2 := readPlanFor(t, pool, s2.ID)
			if p1.SeparateAudio != mode.separate || p2.SeparateAudio != mode.separate {
				t.Fatalf("separateAudio = (%t, %t), want %t", p1.SeparateAudio, p2.SeparateAudio, mode.separate)
			}
			v1 := activeVideoStream(p1)
			v2 := activeVideoStream(p2)
			assertLiveGPUVideo(t, "viewer 1", v1)
			assertLiveGPUVideo(t, "viewer 2", v2)
			if v1.Hash != v2.Hash {
				t.Fatalf("shared viewers got different video spec hashes: %s vs %s", v1.Hash, v2.Hash)
			}

			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`); n != 1 {
				t.Fatalf("expected 1 shared GPU video job, got %d", n)
			}
			var jobID int64
			if err := pool.QueryRow(ctx, `SELECT id FROM transcode_jobs WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`).Scan(&jobID); err != nil {
				t.Fatal(err)
			}
			if n := countRows(t, pool, `SELECT count(DISTINCT play_session_id) FROM transcode_viewers
				WHERE job_id = $1 AND spec_hash = $2 AND play_session_id = ANY($3)`,
				jobID, v1.Hash, []string{s1.ID, s2.ID}); n != 2 {
				t.Fatalf("expected both playback sessions attached to shared GPU job %d, got %d", jobID, n)
			}
			if mode.separate {
				if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'audio'`); n != 1 {
					t.Fatalf("expected 1 shared audio job, got %d", n)
				}
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Prepared')::boolean, false)`); n != 0 {
				t.Fatalf("got %d Prepared=true jobs, want 0", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM prepared_renditions`); n != 0 {
				t.Fatalf("got %d prepared_renditions rows, want 0", n)
			}
		})

		t.Run(mode.name+"/independent-and-over-budget-refused", func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			filmA, versionsA, loc := seed4KHDRFilm(t, pool)
			filmB, versionsB, _ := seed4KHDRFilm(t, pool)
			filmC, versionsC, _ := seed4KHDRFilm(t, pool)
			seedQualifiedGPUWorker(t, pool, 3.4, uhd630Classes)

			service := explainService(pool)
			service.Prepare = []string{loc}
			service.Making = &transcode.Jobs{Pool: pool}
			viewer1 := seedUniqueViewer(t, pool)
			viewer2 := seedUniqueViewer(t, pool)
			viewer3 := seedUniqueViewer(t, pool)

			sA, err := service.Start(ctx, viewer1, Request{TitleID: filmA, Versions: versionsA, Device: mode.device()})
			if err != nil {
				t.Fatalf("film A GPU Play failed: %v", err)
			}
			sB, err := service.Start(ctx, viewer2, Request{TitleID: filmB, Versions: versionsB, Device: mode.device()})
			if err != nil {
				t.Fatalf("film B GPU Play failed: %v", err)
			}
			pA := readPlanFor(t, pool, sA.ID)
			pB := readPlanFor(t, pool, sB.ID)
			if pA.SeparateAudio != mode.separate || pB.SeparateAudio != mode.separate {
				t.Fatalf("separateAudio = (%t, %t), want %t", pA.SeparateAudio, pB.SeparateAudio, mode.separate)
			}
			vA := activeVideoStream(pA)
			vB := activeVideoStream(pB)
			assertLiveGPUVideo(t, "film A", vA)
			assertLiveGPUVideo(t, "film B", vB)
			if vA.Hash == vB.Hash {
				t.Fatalf("independent films unexpectedly shared video spec hash %s", vA.Hash)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_nodes`); n != 1 {
				t.Fatalf("expected 1 worker node, got %d", n)
			}
			if n := countRows(t, pool, `SELECT count(DISTINCT spec_hash) FROM transcode_jobs WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`); n != 2 {
				t.Fatalf("expected 2 distinct GPU video jobs, got %d", n)
			}

			// Third independent 4K HDR stream exceeds the 2-session GPU budget
			// while jobs are reserved; CPU rehearsal 0.59x cannot hold it, so
			// Play preserves machines-busy rather than over-admitting GPU.
			if _, err := service.Start(ctx, viewer3, Request{TitleID: filmC, Versions: versionsC, Device: mode.device()}); !errors.Is(err, MachinesBusy) {
				t.Fatalf("3rd 4K HDR Play (reserved) = %v, want %v", err, MachinesBusy)
			}

			// Same refusal holds once both GPU jobs are running on the worker.
			if _, err := pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'running', reserved = false, worker = 'gpu-worker', lease_expires_at = now() + interval '1 hour'
				WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`); err != nil {
				t.Fatal(err)
			}
			if _, err := service.Start(ctx, viewer3, Request{TitleID: filmC, Versions: versionsC, Device: mode.device()}); !errors.Is(err, MachinesBusy) {
				t.Fatalf("3rd 4K HDR Play (running) = %v, want %v", err, MachinesBusy)
			}

			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`); n != 2 {
				t.Fatalf("expected GPU video job count to stay 2, got %d", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND COALESCE(spec->>'Encoder', '') = ''`); n != 0 {
				t.Fatalf("expected 0 CPU video jobs when CPU cannot hold 3rd stream, got %d", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Prepared')::boolean, false)`); n != 0 {
				t.Fatalf("got %d Prepared=true jobs, want 0", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM prepared_renditions`); n != 0 {
				t.Fatalf("got %d prepared_renditions rows, want 0", n)
			}
		})

		t.Run(mode.name+"/over-budget-cpu-fallback", func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			filmA, versionsA, loc := seed4KHDRFilm(t, pool)
			filmB, versionsB, _ := seed4KHDRFilm(t, pool)
			filmC, versionsC, _ := seed4KHDRFilm(t, pool)
			seedQualifiedGPUWorker(t, pool, 8, capableClasses)

			service := explainService(pool)
			service.Prepare = []string{loc}
			service.Making = &transcode.Jobs{Pool: pool}
			viewer1 := seedUniqueViewer(t, pool)
			viewer2 := seedUniqueViewer(t, pool)
			viewer3 := seedUniqueViewer(t, pool)

			sA, err := service.Start(ctx, viewer1, Request{TitleID: filmA, Versions: versionsA, Device: mode.device()})
			if err != nil {
				t.Fatalf("film A GPU Play failed: %v", err)
			}
			sB, err := service.Start(ctx, viewer2, Request{TitleID: filmB, Versions: versionsB, Device: mode.device()})
			if err != nil {
				t.Fatalf("film B GPU Play failed: %v", err)
			}
			vA := activeVideoStream(readPlanFor(t, pool, sA.ID))
			vB := activeVideoStream(readPlanFor(t, pool, sB.ID))
			assertLiveGPUVideo(t, "film A", vA)
			assertLiveGPUVideo(t, "film B", vB)
			if vA.Hash == vB.Hash {
				t.Fatalf("independent films unexpectedly shared video spec hash %s", vA.Hash)
			}

			// Mark both GPU jobs running on the single worker (4/4 GPU units,
			// 2.0/8.0 cores used); 6.0 cores remain for live CPU libx264.
			if _, err := pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'running', reserved = false, worker = 'gpu-worker', lease_expires_at = now() + interval '1 hour'
				WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`); err != nil {
				t.Fatal(err)
			}

			sC, err := service.Start(ctx, viewer3, Request{TitleID: filmC, Versions: versionsC, Device: mode.device()})
			if err != nil {
				t.Fatalf("3rd 4K HDR Play CPU fallback failed: %v", err)
			}
			pC := readPlanFor(t, pool, sC.ID)
			if pC.SeparateAudio != mode.separate {
				t.Fatalf("3rd stream separateAudio = %t, want %t", pC.SeparateAudio, mode.separate)
			}
			vC := activeVideoStream(pC)
			if vC.Spec.Prepared || vC.Spec.Encoder != "" || vC.Spec.EncodeRC != "" || vC.Spec.GPUVPPScale || vC.Spec.GPUToneMap {
				t.Fatalf("3rd stream expected live CPU libx264 fallback, got %+v", vC.Spec)
			}
			if vC.Hash == vA.Hash || vC.Hash == vB.Hash {
				t.Fatalf("CPU fallback stream %s collided with GPU spec hash (%s, %s)", vC.Hash, vA.Hash, vB.Hash)
			}

			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND spec->>'Encoder' = 'h264_vaapi'`); n != 2 {
				t.Fatalf("expected exactly 2 GPU video jobs, got %d", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE kind = 'muxed' AND COALESCE(spec->>'Encoder', '') = '' AND COALESCE((spec->>'Prepared')::boolean, false) = false`); n != 1 {
				t.Fatalf("expected 1 live CPU video job for 3rd stream, got %d", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM transcode_jobs WHERE COALESCE((spec->>'Prepared')::boolean, false)`); n != 0 {
				t.Fatalf("got %d Prepared=true jobs, want 0", n)
			}
			if n := countRows(t, pool, `SELECT count(*) FROM prepared_renditions`); n != 0 {
				t.Fatalf("got %d prepared_renditions rows, want 0", n)
			}
		})
	}
}
