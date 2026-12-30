//go:build integration

package collection_test

import (
	"context"
	"encoding/json"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

func TestInspectionPersistsDolbyVisionProfile7LayerWithoutExtraProbes(t *testing.T) {
	setting, runs := countingFFprobe(t)
	deploy := newRig(t)
	deploy.disk("films")
	folder := t.TempDir()

	films := []struct {
		key       string
		p7        bool
		rpu       *testenv.DVRPU
		wantLayer string
		omitKey   bool
	}{
		{"Alpha (2001).mp4", true, &testenv.DVRPU{CoefLog2Denom: 14}, media.DolbyVisionMEL, false},
		{"Bravo (2002).mp4", true, &testenv.DVRPU{CoefLog2Denom: 14, ELSpatial: true, NLQOffset: 512, SlopeFrac: 1024, ThresholdFrac: 64}, media.DolbyVisionFEL, false},
		{"Charlie (2003).mp4", true, nil, media.DolbyVisionUnknown, false},
		{"Delta (2004).mp4", false, nil, "", true},
	}

	for _, f := range films {
		path := folder + "/" + f.key
		var err error
		if f.p7 {
			err = testenv.MakeDVProfile7Film(path, f.rpu)
		} else {
			err = testenv.MakeHDRFilm(path, testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1})
		}
		if err != nil {
			t.Fatal(err)
		}
		deploy.put("films", f.key, fileBytes(t, path))
	}

	process := deploy.startOn(setting)

	storedByKey := map[string]stored{}
	for _, f := range films {
		cur := deploy.awaitRead("films", f.key)
		storedByKey[f.key] = cur
		facts := cur.tracks(t)
		if facts.Picture == nil || facts.Picture.DolbyVision == nil {
			t.Fatalf("%s: missing dolbyVision: %+v", f.key, facts.Picture)
		}
		if got := facts.Picture.DolbyVision.EnhancementLayer; got != f.wantLayer {
			t.Errorf("%s: EnhancementLayer = %q, want %q", f.key, got, f.wantLayer)
		}
		var raw struct {
			Picture struct {
				DolbyVision map[string]any `json:"dolbyVision"`
			} `json:"picture"`
		}
		if err := json.Unmarshal([]byte(cur.TracksJSON), &raw); err != nil {
			t.Fatal(err)
		}
		_, hasKey := raw.Picture.DolbyVision["enhancementLayer"]
		if f.omitKey && hasKey {
			t.Errorf("%s: expected enhancementLayer omitted, got %v", f.key, raw.Picture.DolbyVision)
		}
		if !f.omitKey && !hasKey {
			t.Errorf("%s: expected enhancementLayer persisted, got %v", f.key, raw.Picture.DolbyVision)
		}
	}

	// Unchanged rescan must not re-probe or mutate readings or track identities.
	beforeRuns := runs()
	deploy.scan(process)
	if runs() != beforeRuns {
		t.Errorf("unchanged rescan ran ffprobe %d extra times", runs()-beforeRuns)
	}
	for _, f := range films {
		after, ok := deploy.storedNow("films", f.key)
		if !ok {
			t.Fatalf("%s: reading disappeared after unchanged rescan", f.key)
		}
		prev := storedByKey[f.key]
		if after.ID != prev.ID || after.TrackList != prev.TrackList || after.TracksJSON != prev.TracksJSON {
			t.Errorf("%s: unchanged rescan mutated reading", f.key)
		}
	}

	// Pre-upgrade Profile 7 row without enhancementLayer decodes cleanly as empty/unknown.
	ctx := context.Background()
	pool := deploy.pool(deploy.db.User, deploy.db.Password)
	defer pool.Close()
	alpha := storedByKey["Alpha (2001).mp4"]
	deploy.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{picture,dolbyVision}', (tracks->'picture'->'dolbyVision') - 'enhancementLayer') WHERE id = $1::uuid`, alpha.ID)

	var decoded media.Reading
	if err := pool.QueryRow(ctx, `SELECT tracks FROM readings WHERE id = $1::uuid`, alpha.ID).Scan(&decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Picture == nil || decoded.Picture.DolbyVision == nil || decoded.Picture.DolbyVision.EnhancementLayer != "" {
		t.Fatalf("legacy P7 reading = %+v, want empty EnhancementLayer", decoded.Picture)
	}
	itemID, sourceID := firstItemAndSourceID(t, deploy, "Alpha (2001).mp4")
	versions, err := collection.Versions(ctx, pool, itemID)
	if err != nil || len(versions) != 1 || versions[0].State != "read" || versions[0].Picture.HDR != "dolby-vision" {
		t.Fatalf("legacy collection.Versions: %+v err=%v", versions, err)
	}
	sources := &library.Sources{Pool: pool, Made: "made"}
	src, found, err := sources.Source(ctx, itemID, sourceID)
	if err != nil || !found || src.Streams[0].VideoRangeType != "DOVIWithEL" {
		t.Fatalf("legacy Sources.Source: found=%v err=%v stream=%+v", found, err, src.Streams)
	}
}
