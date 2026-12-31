//go:build integration

package playback

import (
	"context"
	"errors"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

func TestReservePreservesBusyAlternateGPUFallbackRefusal(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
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
	copies, _, err := collection.Copies(ctx, pool, title)
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %v (%v)", copies, err)
	}

	// Full GPU worker (cooled down / refused permanently via slow_workers) +
	// LP GPU worker whose 2-unit GPU encode budget is currently saturated by
	// another 4K GPU job. CPU fallback cannot hold 4K HDR on 3.4 cores with
	// 0.59x rehearsal. Play must preserve machines-busy from the LP GPU
	// fallback rather than returning machines-too-slow from the primary or CPU.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes
		(id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget, gpu_decode_profiles, class_cores)
		VALUES
			('gpu-full', 'worker', 3.4, 4, 3.4, now() + interval '1 hour', $1, $2, $3, '{h264,hevc10}',
			 '{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_full": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 2}'::jsonb),
			('gpu-lp', 'worker', 3.4, 4, 3.4, now() + interval '1 hour', $1, $2, $3, '{h264,hevc10}',
			 '{"live-tonemap-4k": 3.4, "rehearsal": 0.59, "gpu_enc_h264_vaapi_lp": 1, "gpu_rc_vbr": 1, "gpu_vpp_scale": 1, "gpu_vpp_tonemap": 1, "gpu_enc_budget": 2}'::jsonb)`,
		spec.OutputVersion, int64(32)<<30, int64(64)<<30); err != nil {
		t.Fatal(err)
	}

	service := explainService(pool)
	service.Making = &transcode.Jobs{Pool: pool}
	who := seedViewer(t, pool)

	// Run one Play first to learn the exact primary (full) spec hash, then end it
	// and mark gpu-full cooled down for that spec hash while saturating gpu-lp.
	first, err := service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: combinedAACDevice()})
	if err != nil {
		t.Fatalf("initial Play failed: %v", err)
	}
	fullHash := readPlanFor(t, pool, first.ID).Streams[pictureStream].Hash
	if _, err := pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO spec_generations (spec_hash, generation, slow_workers, slow_cause, slow_at)
		VALUES ($1, 0, ARRAY['gpu-full'], 'machine', now())`, fullHash); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs
		(spec_hash, spec, owner, worker, start_segment, next_segment, state, kind, cost, memory, scratch, output_version, lease_expires_at, created_at)
		VALUES ('busy-lp', '{"Encoder":"h264_vaapi","EncodeEntrypoint":"lp","EncodeRC":"vbr","GPUVPPScale":true,"GPUToneMap":true,"SourceHeight":2160,"Height":1080,"ToneMap":"smpte2084"}',
			'other', 'gpu-lp', 0, 0, 'running', 'muxed', 1.0, 0, 0, $1, now() + interval '1 hour', now())`,
		spec.OutputVersion); err != nil {
		t.Fatal(err)
	}

	// Primary (full) is refused permanently (NoWorkerHoldsIt + SlowPair),
	// alternate (lp) is busy (NoWorkerWithFreeCores), CPU is too slow (0.59x).
	// Wait/refusal must be machines-busy (not machines-too-slow).
	_, err = service.Start(ctx, who, Request{TitleID: title, Versions: versions, Device: combinedAACDevice()})
	if err == nil {
		t.Fatal("expected refusal when full is cooled down and lp is busy")
	}
	var refused Refusal
	if !errors.As(err, &refused) || refused != MachinesBusy {
		t.Fatalf("refusal = %v, want %s", err, MachinesBusy)
	}
}
