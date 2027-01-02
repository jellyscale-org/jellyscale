//go:build integration

package playback

import (
	"context"
	"testing"
	"time"
)

// A refused ask whose playback ended while it was refused, by the viewer's stop or
// by another replica's check, is answered as ended at once. The ended playback is
// charged nothing and has no made location noted as failing it, and its recovery
// is neither counted nor logged: no incident began on a playback that is over.
func TestARefusedAskOfAPlaybackThatEndedMeanwhileIsAnsweredEndedAndChargesNothing(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	for _, why := range []cause{noWorkerTook, storeKeptFailing} {
		t.Run(why.code, func(t *testing.T) {
			_, playbackID := livePlayback(t, pool)
			aged(t, pool, playbackID, `ended_at = now(), ended_because = 'ended'`)
			// The ask's hold has run out, so no answer here waits for it.
			expired := make(chan struct{})
			close(expired)
			startedBefore := counterValue(t, recoveries.WithLabelValues("other", "started", why.code))

			var got error
			lines := logged(t, func() {
				kind := bottleneckStarvation
				if why == storeKeptFailing {
					kind = bottleneckStore
				}
				got = (&Service{Pool: pool}).waitOut(ctx, Link{PlaybackID: playbackID}, pictureStream, segmentAsk{begin: time.Now(), expired: expired}, why, kind, false,
					func() { t.Error("a playback that had ended was ended again") })
			})

			if got != Ended {
				t.Errorf("a refused ask of an ended playback was answered %v, want %v", got, Ended)
			}
			if len(lines) != 0 {
				t.Errorf("an ended playback logged %v, want nothing", lines)
			}
			if added := counterValue(t, recoveries.WithLabelValues("other", "started", why.code)) - startedBefore; added != 0 {
				t.Errorf("an ended playback counted %v incidents, want none", added)
			}
			var charged bool
			if err := pool.QueryRow(ctx, `SELECT incident_used_ms IS NOT NULL OR incident_at IS NOT NULL OR healthy_since IS NOT NULL OR store_failing_since IS NOT NULL
				FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&charged); err != nil {
				t.Fatal(err)
			}
			if charged {
				t.Error("a refused ask was charged to a playback that had ended")
			}
		})
	}
}
