//go:build integration

package playback_test

import (
	"net/http"
	"testing"
)

func dv7TransformDevice(transforms []map[string]any, failed []map[string]any) map[string]any {
	video := map[string]any{
		"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153,
		"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
		"ranges":              []string{"sdr", "hdr10", "dolby-vision"},
		"dolbyVisionProfiles": []int{5, 8},
	}
	if transforms != nil {
		video["dolbyVisionTransformations"] = transforms
	}
	device := map[string]any{
		"delivery": []string{"file", "hls"},
		"file": map[string]any{
			"containers":           []string{"mkv", "mp4"},
			"choosesAudio":         true,
			"subtitlesByContainer": map[string][]string{},
		},
		"video": []map[string]any{video},
		"audio": []map[string]any{
			{"codec": "truehd", "maxChannels": 8},
			{"codec": "dts", "maxChannels": 8},
			{"codec": "eac3", "maxChannels": 8},
			{"codec": "aac", "maxChannels": 2},
		},
		// Direct Play reads device.audio only; keep device.hls.audio empty to
		// mirror clients that do not declare lossless audio over HLS.
		"hls": map[string]any{
			"audio": []map[string]any{},
		},
	}
	if failed != nil {
		device["failedTransformations"] = failed
	}
	return device
}

func octaveDV7Transforms() []map[string]any {
	return []map[string]any{
		{
			"from":              "7.6",
			"to":                "8.1",
			"enhancementLayers": []string{"mel"},
			"containers":        []string{"mkv"},
		},
		{
			"from":       "7.6",
			"to":         "hdr10",
			"containers": []string{"mkv"},
		},
	}
}

func dv7NativeDevice() map[string]any {
	device := dv7TransformDevice(octaveDV7Transforms(), nil)
	device["video"] = append(device["video"].([]map[string]any), map[string]any{
		"codec": "hevc", "profiles": []string{"main-10"}, "maxLevel": 153,
		"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
		"ranges": []string{"dolby-vision"}, "dolbyVisionProfiles": []int{7},
	})
	return device
}

func setDV7Reading(t *testing.T, deploy *rig, versionID, container, layer string) {
	t.Helper()
	deploy.sql(`UPDATE readings SET
		container = $2,
		tracks = jsonb_set(
			jsonb_set(
				tracks,
				'{picture,dolbyVision}',
				jsonb_build_object('profile', 7, 'level', 6, 'compatibility', 6, 'enhancementLayer', $3::text),
				true
			),
			'{tracks}',
			'[{"index":1,"kind":"audio","codec":"truehd","profile":"Dolby Atmos","channels":8,"language":"eng","default":true}]'::jsonb,
			true
		)
		WHERE id = $1::uuid`, versionID, container, layer)
}

func TestDolbyVisionProfile7NegotiationAndFailureIsolation(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Copper Lantern (2021).mp4": hdrFilm(t, 7, 6),
	})

	titleID := deploy.filmID("Copper Lantern")
	versionID := deploy.onlyVersion(titleID).ID
	melTitle, melVersion := titleID, versionID
	unknownTitle, unknownVersion := titleID, versionID
	felTitle, felVersion := titleID, versionID
	mp4Title, mp4Version := titleID, versionID

	type playResp struct {
		ID          string `json:"id"`
		Delivery    string `json:"delivery"`
		Link        string `json:"link"`
		RenditionID string `json:"renditionId"`
		How         struct {
			Picture struct {
				Sent              string `json:"sent"`
				HDR               string `json:"hdr"`
				Shown             string `json:"shown"`
				RangePreservation string `json:"rangePreservation"`
				SourceProfile     string `json:"sourceProfile"`
				EnhancementLayer  string `json:"enhancementLayer"`
				DeliveredProfile  string `json:"deliveredProfile"`
				Transform         string `json:"transform"`
			} `json:"picture"`
			Sound struct {
				Sent string `json:"sent"`
			} `json:"sound"`
			Why []string `json:"why"`
		} `json:"how"`
		Audio []struct {
			Delivery string `json:"delivery"`
		} `json:"audio"`
	}

	assertDirect := func(t *testing.T, titleID, versionID string, device map[string]any,
		wantHDR, wantShown, wantPreservation, wantLayer, wantDelivered, wantTransform string) playResp {
		t.Helper()
		var got playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": device}), http.StatusCreated, &got)
		if got.Delivery != "file" {
			t.Fatalf("delivery = %q, want file", got.Delivery)
		}
		if got.How.Picture.Sent != "as-it-is" || got.How.Sound.Sent != "as-it-is" {
			t.Errorf("sent = picture:%q sound:%q, want as-it-is/as-it-is", got.How.Picture.Sent, got.How.Sound.Sent)
		}
		if got.How.Picture.HDR != wantHDR || got.How.Picture.Shown != wantShown {
			t.Errorf("hdr/shown = %q/%q, want %q/%q", got.How.Picture.HDR, got.How.Picture.Shown, wantHDR, wantShown)
		}
		if got.How.Picture.RangePreservation != wantPreservation {
			t.Errorf("rangePreservation = %q, want %q", got.How.Picture.RangePreservation, wantPreservation)
		}
		if got.How.Picture.SourceProfile != "7.6" ||
			got.How.Picture.EnhancementLayer != wantLayer ||
			got.How.Picture.DeliveredProfile != wantDelivered ||
			got.How.Picture.Transform != wantTransform {
			t.Errorf("DV picture fields = %+v, want source=7.6 layer=%q delivered=%q transform=%q",
				got.How.Picture, wantLayer, wantDelivered, wantTransform)
		}
		if len(got.Audio) == 0 || got.Audio[0].Delivery != "in-file" {
			t.Errorf("audio = %+v, want untouched in-file audio", got.Audio)
		}
		offered := playableRenditionMaps(t, deploy.playability(titleID, device).entry(t, versionID))
		if len(offered) == 0 {
			t.Fatal("playability returned no renditions")
		}
		if got.RenditionID != offered[0]["id"] {
			t.Errorf("renditionId = %q, want %v", got.RenditionID, offered[0]["id"])
		}
		listed := offered[0]["picture"].(map[string]any)
		if listed["rangePreservation"] != wantPreservation ||
			listed["sourceProfile"] != "7.6" ||
			listed["enhancementLayer"] != wantLayer ||
			listed["deliveredProfile"] != wantDelivered {
			t.Errorf("playability picture = %v, want match with Play", listed)
		}
		var deliv struct {
			How struct {
				Picture map[string]any `json:"picture"`
			} `json:"how"`
		}
		deploy.decode(fetch(t, deploy.base, "/api/v1/playbacks/"+got.ID+"/delivery", map[string]string{
			"Authorization": "Bearer " + deploy.credential,
		}), http.StatusOK, &deliv)
		if deliv.How.Picture["rangePreservation"] != wantPreservation ||
			deliv.How.Picture["deliveredProfile"] != wantDelivered {
			t.Errorf("getPlaybackDelivery picture = %v, want preservation=%q delivered=%q",
				deliv.How.Picture, wantPreservation, wantDelivered)
		}
		return got
	}

	t.Run("1 native Profile 7 Direct Play uses full-preservation", func(t *testing.T) {
		setDV7Reading(t, deploy, melVersion, "mkv", "mel")
		assertDirect(t, melTitle, melVersion, dv7NativeDevice(),
			"dolby-vision", "dolby-vision", "full-preservation", "mel", "7.6", "")
	})

	t.Run("2 MEL chooses client-side 7.6 to 8.1 Direct Play with TrueHD Atmos", func(t *testing.T) {
		setDV7Reading(t, deploy, melVersion, "mkv", "mel")
		assertDirect(t, melTitle, melVersion, dv7TransformDevice(octaveDV7Transforms(), nil),
			"dolby-vision", "dolby-vision", "dynamic-metadata-preservation", "mel", "8.1", "7.6->8.1")
	})

	t.Run("3 unknown offers 7.6 to 8.1 Direct Play marked unknown for frame-1 check", func(t *testing.T) {
		setDV7Reading(t, deploy, unknownVersion, "mkv", "unknown")
		assertDirect(t, unknownTitle, unknownVersion, dv7TransformDevice(octaveDV7Transforms(), nil),
			"dolby-vision", "dolby-vision", "dynamic-metadata-preservation", "unknown", "8.1", "7.6->8.1")
	})

	t.Run("4 FEL skips MEL-only 8.1 and selects 7.6 to hdr10 Direct Play with TrueHD Atmos", func(t *testing.T) {
		setDV7Reading(t, deploy, felVersion, "mkv", "fel")
		assertDirect(t, felTitle, felVersion, dv7TransformDevice(octaveDV7Transforms(), nil),
			"dolby-vision", "hdr10", "base-layer-preservation", "fel", "hdr10", "7.6->hdr10")
	})

	t.Run("5 failed 7.6 to 8.1 transform falls back cleanly to 7.6 to hdr10 without poisoning copy_failures", func(t *testing.T) {
		setDV7Reading(t, deploy, melVersion, "mkv", "mel")
		jobsBefore := deploy.count(`SELECT count(*) FROM transcode_jobs`)
		failuresBefore := deploy.count(`SELECT count(*) FROM copy_failures`)

		device := dv7TransformDevice(octaveDV7Transforms(), []map[string]any{
			{"versionId": melVersion, "from": "7.6", "to": "8.1", "reason": "transform-failed"},
		})
		assertDirect(t, melTitle, melVersion, device,
			"dolby-vision", "hdr10", "base-layer-preservation", "mel", "hdr10", "7.6->hdr10")

		if got := deploy.count(`SELECT count(*) FROM transcode_jobs`); got != jobsBefore {
			t.Errorf("transcode_jobs grew from %d to %d after isolated transform failure", jobsBefore, got)
		}
		if got := deploy.count(`SELECT count(*) FROM copy_failures`); got != failuresBefore {
			t.Errorf("copy_failures grew from %d to %d after isolated transform failure", failuresBefore, got)
		}
	})

	t.Run("6 legacy non-declaring client still receives stripped HLS copy", func(t *testing.T) {
		setDV7Reading(t, deploy, melVersion, "mkv", "mel")
		legacy := map[string]any{
			"delivery": []string{"file", "hls"},
			"file":     map[string]any{"containers": []string{"mkv", "mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}},
			"video": []map[string]any{{
				"codec": "hevc", "profiles": []string{"main-10"}, "maxLevel": 153,
				"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
				"ranges": []string{"hdr10", "dolby-vision"}, "dolbyVisionProfiles": []int{5, 8},
			}},
			"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
		}
		var got playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": melTitle, "device": legacy}), http.StatusCreated, &got)
		if got.Delivery != "hls" || !hlsLink.MatchString(got.Link) {
			t.Fatalf("legacy client got delivery=%q link=%q, want stripped HLS copy", got.Delivery, got.Link)
		}
		if got.How.Picture.HDR != "hdr10" || got.How.Picture.Shown != "hdr10" ||
			got.How.Picture.RangePreservation != "base-layer-preservation" ||
			got.How.Picture.SourceProfile != "7.6" ||
			got.How.Picture.DeliveredProfile != "hdr10" ||
			got.How.Picture.Transform != "" {
			t.Errorf("unexpected legacy HLS picture: %+v", got.How.Picture)
		}
	})

	t.Run("7 container mismatch MP4 does not select MKV-only transform", func(t *testing.T) {
		setDV7Reading(t, deploy, mp4Version, "mp4", "mel")
		device := dv7TransformDevice(octaveDV7Transforms(), nil)
		device["hls"] = map[string]any{
			"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
		}
		var got playResp
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": mp4Title, "device": device}), http.StatusCreated, &got)
		if got.Delivery != "hls" || !hlsLink.MatchString(got.Link) {
			t.Fatalf("MP4 with MKV-only transform got delivery=%q link=%q, want stripped HLS copy", got.Delivery, got.Link)
		}
		if got.How.Picture.Transform != "" ||
			got.How.Picture.RangePreservation != "base-layer-preservation" ||
			got.How.Picture.DeliveredProfile != "hdr10" {
			t.Errorf("unexpected MP4 fallback picture: %+v", got.How.Picture)
		}
	})
}
