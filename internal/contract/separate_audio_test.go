package contract

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/playback"
)

// The separate video and audio surface is additive in v1: every new request
// and response field is optional, identity advertises device.hls.separateAudio
// and reportPlayback's audioTrackId, and TrackDelivery keeps existing entries
// valid for apps that do not opt in.
func TestSeparateAudioContractIsAdditive(t *testing.T) {
	server := readyServer(t)

	idRec := httptest.NewRecorder()
	server.ServeHTTP(idRec, httptest.NewRequest(http.MethodGet, "/api", nil))
	if idRec.Code != http.StatusOK {
		t.Fatalf("identity: status %d, body %q", idRec.Code, idRec.Body.String())
	}
	var identity struct {
		Versions []struct {
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(idRec.Body.Bytes(), &identity); err != nil {
		t.Fatal(err)
	}
	if len(identity.Versions) != 1 {
		t.Fatalf("identity lists %d versions, want 1", len(identity.Versions))
	}
	if fields := identity.Versions[0].OptionalFields["startPlayback"]; !slices.Contains(fields, "device.hls.separateAudio") {
		t.Errorf("startPlayback optionalFields = %v, want device.hls.separateAudio", fields)
	}
	if fields := identity.Versions[0].OptionalFields["reportPlayback"]; !slices.Contains(fields, "audioTrackId") || !slices.Contains(fields, "hlsRenditionId") {
		t.Errorf("reportPlayback optionalFields = %v, want audioTrackId and hlsRenditionId", fields)
	}

	docRec := httptest.NewRecorder()
	server.ServeHTTP(docRec, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if docRec.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", docRec.Code, docRec.Body.String())
	}
	type schemaProp struct {
		Type        any    `json:"type"`
		Description string `json:"description"`
	}
	type schemaObj struct {
		Required   []string              `json:"required"`
		Properties map[string]schemaProp `json:"properties"`
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Description string `json:"description"`
			Responses   map[string]struct {
				Content map[string]struct {
					Examples map[string]json.RawMessage `json:"examples"`
				} `json:"content"`
			} `json:"responses"`
		} `json:"paths"`
		Components struct {
			Schemas struct {
				DeviceStatement struct {
					Properties struct {
						HLS schemaObj `json:"hls"`
					} `json:"properties"`
				} `json:"DeviceStatement"`
				TrackDelivery    schemaObj `json:"TrackDelivery"`
				PlaybackReport   schemaObj `json:"PlaybackReport"`
				PlaybackDelivery schemaObj `json:"PlaybackDelivery"`
				Playback         schemaObj `json:"Playback"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(docRec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}

	hls := doc.Components.Schemas.DeviceStatement.Properties.HLS
	if prop, ok := hls.Properties["separateAudio"]; !ok || prop.Type != "boolean" {
		t.Errorf("DeviceStatement.hls.separateAudio = %+v (ok %v), want optional boolean", prop, ok)
	}
	if slices.Contains(hls.Required, "separateAudio") {
		t.Error("DeviceStatement.hls requires separateAudio, breaking existing clients")
	}

	td := doc.Components.Schemas.TrackDelivery
	for _, field := range []string{"hlsRenditionId", "hlsRenditions", "groupId", "name", "codec", "channels", "switch"} {
		if _, ok := td.Properties[field]; !ok {
			t.Errorf("TrackDelivery missing optional field %s", field)
		}
		if slices.Contains(td.Required, field) {
			t.Errorf("TrackDelivery requires %s, breaking non-declaring clients", field)
		}
	}
	if !strings.Contains(td.Properties["delivery"].Description, "separate-stream") {
		t.Error("TrackDelivery.delivery does not describe separate-stream")
	}
	if !strings.Contains(td.Properties["switch"].Description, "in-session") ||
		!strings.Contains(td.Properties["switch"].Description, "new-play") ||
		!strings.Contains(td.Properties["switch"].Description, "Open:") {
		t.Errorf("TrackDelivery.switch missing expected values or open-value guidance: %q", td.Properties["switch"].Description)
	}

	if slices.Contains(doc.Components.Schemas.PlaybackReport.Required, "audioTrackId") ||
		slices.Contains(doc.Components.Schemas.PlaybackReport.Required, "hlsRenditionId") {
		t.Error("PlaybackReport requires audioTrackId or hlsRenditionId, breaking existing clients")
	}
	if _, ok := doc.Components.Schemas.PlaybackReport.Properties["hlsRenditionId"]; !ok {
		t.Error("PlaybackReport missing optional hlsRenditionId")
	}
	if slices.Contains(doc.Components.Schemas.PlaybackDelivery.Required, "selectedAudioTrackId") {
		t.Error("PlaybackDelivery requires selectedAudioTrackId, breaking older replicas")
	}

	start := doc.Paths["/api/{version}/playbacks"]["post"]
	if _, ok := start.Responses["201"].Content["application/json"].Examples["separate-audio"]; !ok {
		t.Error("startPlayback 201 missing separate-audio example")
	}

	playlistDesc := doc.Paths["/api/stream/{version}/playbacks/{link}/main.m3u8"]["get"].Description
	for _, want := range []string{
		"STABLE-RENDITION-ID",
		"GROUP-ID",
		"NAME",
		"Incompatible audio codecs never share a GROUP-ID",
		"excluded from playable EXT-X-MEDIA entries",
		"within one audio frame of video",
		"late- or early-starting copied audio",
		"variable-frame-rate video",
		"two-audio overlap",
		"(GROUP-ID, NAME)",
		"(NAME, codec/channels)",
		"identical NAME, LANGUAGE, DEFAULT, AUTOSELECT, and CHARACTERISTICS",
		"AUTOSELECT=YES with CHARACTERISTICS=\"public.accessibility.describes-video\"",
		"BCP 47 (RFC 5646)",
		"und when unknown",
	} {
		if !strings.Contains(playlistDesc, want) {
			t.Errorf("getPlaybackPlaylist description missing %q", want)
		}
	}

	reportDesc := doc.Paths["/api/{version}/playbacks/{playbackId}/reports"]["post"].Description
	if !strings.Contains(reportDesc, "on every report") {
		t.Errorf("reportPlayback description does not require sending active audio on every report: %q", reportDesc)
	}
	selectedDesc := doc.Components.Schemas.Playback.Properties["selectedAudioTrackId"].Description
	if !strings.Contains(selectedDesc, "before starting playback") {
		t.Errorf("Playback.selectedAudioTrackId description does not require initial selection: %q", selectedDesc)
	}

	streamDesc := doc.Paths["/api/stream/{version}/playbacks/{link}/{stream}/index.m3u8"]["get"].Description
	for _, want := range []string{"EXT-X-TARGETDURATION", "bounded concurrent prefetch", "Retry-After", "410 playback-ended"} {
		if !strings.Contains(streamDesc, want) {
			t.Errorf("getPlaybackStreamPlaylist description missing %q", want)
		}
	}

	segmentDesc := doc.Paths["/api/stream/{version}/playbacks/{link}/{stream}/{segment}.mp4"]["get"].Description
	for _, want := range []string{"503 unavailable", "Retry-After", "410 playback-ended", "404 not-offered", "two-audio overlap"} {
		if !strings.Contains(segmentDesc, want) {
			t.Errorf("getPlaybackSegment description missing %q", want)
		}
	}
}

// Combined playbacks without separate-audio metadata serialize none of the new
// TrackDelivery fields, preserving zero wire change for non-declaring apps.
func TestCombinedTrackDeliveryOmitsSeparateAudioFields(t *testing.T) {
	started := playback.Started{
		ID: "playback", TitleID: "title", VersionID: "version", Delivery: "hls",
		Audio: []playback.TrackSent{
			{TrackID: "tl.0", Delivery: "in-stream"},
			{TrackID: "tl.1", Delivery: "unavailable", Reason: "not-yet"},
		},
	}
	encoded, err := json.Marshal(playAnswerOf(started, "v1", &playback.Service{}))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Audio []map[string]any `json:"audio"`
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	for i, track := range got.Audio {
		for _, field := range []string{"hlsRenditionId", "hlsRenditions", "groupId", "name", "codec", "channels", "switch"} {
			if _, present := track[field]; present {
				t.Errorf("audio[%d] unexpectedly emitted %s for combined playback", i, field)
			}
		}
	}
}

var (
	attrPattern       = regexp.MustCompile(`([A-Z0-9-]+)=("(?:[^"\\]|\\.)*"|[^,]*)`)
	stableIDPattern   = regexp.MustCompile(`^[A-Za-z0-9+/=._-]+$`)
	streamNamePattern = regexp.MustCompile(`^(p|v|a(?:0|[1-9][0-9]*))$`)
	bcp47Pattern      = regexp.MustCompile(`^[a-z]{2,3}(?:-[A-Z][a-z]{3})?(?:-(?:[A-Z]{2}|[0-9]{3}))?$`)
)

// rawMediaAttrs preserves quotes so quoting rules (DEFAULT/AUTOSELECT unquoted,
// string attributes quoted) can be verified strictly.
func parseRawHLSAttrs(line string) map[string]string {
	attrs := map[string]string{}
	for _, m := range attrPattern.FindAllStringSubmatch(line, -1) {
		attrs[m[1]] = m[2]
	}
	return attrs
}

func isQuotedAttr(raw string) bool {
	return len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"'
}

type hlsMediaEntry struct {
	Type              string
	GroupID           string
	Name              string
	Language          string
	Channels          string
	Default           string
	Autoselect        string
	Characteristics   string
	StableRenditionID string
	URI               string
}

type hlsVariant struct {
	Codecs string
	Audio  string
	URI    string
}

type parsedMasterPlaylist struct {
	Version             int
	IndependentSegments bool
	HasStart            bool
	StartOffset         float64
	StartPrecise        string
	Media               []hlsMediaEntry
	Variants            []hlsVariant
}

type parsedMediaPlaylist struct {
	PlaylistType        string
	Version             int
	TargetDuration      int
	MediaSequence       int
	IndependentSegments bool
	MapURI              string
	HasEndList          bool
	Segments            []struct {
		Duration float64
		URI      string
	}
}

func parseHLSAttrs(line string) map[string]string {
	attrs := map[string]string{}
	for _, m := range attrPattern.FindAllStringSubmatch(line, -1) {
		val := m[2]
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		attrs[m[1]] = val
	}
	return attrs
}

func parseMasterPlaylist(t *testing.T, path string) parsedMasterPlaylist {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || lines[0] != "#EXTM3U" {
		t.Fatalf("%s does not start with #EXTM3U", path)
	}
	var out parsedMasterPlaylist
	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		switch {
		case strings.HasPrefix(line, "#EXT-X-VERSION:"):
			v, err := strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-VERSION:"))
			if err != nil {
				t.Fatalf("%s: bad EXT-X-VERSION %q", path, line)
			}
			out.Version = v
		case line == "#EXT-X-INDEPENDENT-SEGMENTS":
			out.IndependentSegments = true
		case strings.HasPrefix(line, "#EXT-X-START:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-START:"))
			offset, err := strconv.ParseFloat(attrs["TIME-OFFSET"], 64)
			if err != nil {
				t.Fatalf("%s: bad EXT-X-START TIME-OFFSET %q", path, attrs["TIME-OFFSET"])
			}
			out.HasStart = true
			out.StartOffset = offset
			out.StartPrecise = attrs["PRECISE"]
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			rawAttrs := parseRawHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			for _, enumKey := range []string{"TYPE", "DEFAULT", "AUTOSELECT"} {
				if val, ok := rawAttrs[enumKey]; ok && isQuotedAttr(val) {
					t.Errorf("%s: %s must be unquoted enum, got %s", path, enumKey, val)
				}
			}
			for _, strKey := range []string{"GROUP-ID", "NAME", "LANGUAGE", "CHANNELS", "STABLE-RENDITION-ID", "URI", "CHARACTERISTICS"} {
				if val, ok := rawAttrs[strKey]; ok && !isQuotedAttr(val) {
					t.Errorf("%s: %s must be quoted string, got %s", path, strKey, val)
				}
			}
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			out.Media = append(out.Media, hlsMediaEntry{
				Type:              attrs["TYPE"],
				GroupID:           attrs["GROUP-ID"],
				Name:              attrs["NAME"],
				Language:          attrs["LANGUAGE"],
				Channels:          attrs["CHANNELS"],
				Default:           attrs["DEFAULT"],
				Autoselect:        attrs["AUTOSELECT"],
				Characteristics:   attrs["CHARACTERISTICS"],
				StableRenditionID: attrs["STABLE-RENDITION-ID"],
				URI:               attrs["URI"],
			})
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			if i+1 >= len(lines) {
				t.Fatalf("%s: EXT-X-STREAM-INF missing URI line", path)
			}
			i++
			out.Variants = append(out.Variants, hlsVariant{
				Codecs: attrs["CODECS"],
				Audio:  attrs["AUDIO"],
				URI:    strings.TrimSpace(lines[i]),
			})
		}
	}
	return out
}

func parseMediaPlaylist(t *testing.T, path string) parsedMediaPlaylist {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || lines[0] != "#EXTM3U" {
		t.Fatalf("%s does not start with #EXTM3U", path)
	}
	var out parsedMediaPlaylist
	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		switch {
		case strings.HasPrefix(line, "#EXT-X-PLAYLIST-TYPE:"):
			out.PlaylistType = strings.TrimPrefix(line, "#EXT-X-PLAYLIST-TYPE:")
		case strings.HasPrefix(line, "#EXT-X-VERSION:"):
			v, err := strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-VERSION:"))
			if err != nil {
				t.Fatalf("%s: bad EXT-X-VERSION %q", path, line)
			}
			out.Version = v
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			d, err := strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
			if err != nil {
				t.Fatalf("%s: bad EXT-X-TARGETDURATION %q", path, line)
			}
			out.TargetDuration = d
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			s, err := strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			if err != nil {
				t.Fatalf("%s: bad EXT-X-MEDIA-SEQUENCE %q", path, line)
			}
			out.MediaSequence = s
		case line == "#EXT-X-INDEPENDENT-SEGMENTS":
			out.IndependentSegments = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			out.MapURI = attrs["URI"]
		case line == "#EXT-X-ENDLIST":
			out.HasEndList = true
		case strings.HasPrefix(line, "#EXTINF:"):
			rawDur := strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ",")
			dur, err := strconv.ParseFloat(strings.Split(rawDur, ",")[0], 64)
			if err != nil {
				t.Fatalf("%s: bad EXTINF %q", path, line)
			}
			if i+1 >= len(lines) {
				t.Fatalf("%s: EXTINF missing segment URI", path)
			}
			i++
			out.Segments = append(out.Segments, struct {
				Duration float64
				URI      string
			}{Duration: dur, URI: strings.TrimSpace(lines[i])})
		}
	}
	return out
}

func audioCodecOfVariant(codecs string) string {
	parts := strings.Split(codecs, ",")
	if len(parts) < 2 {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

// Every published separate-audio fixture must satisfy RFC 8216bis grouping,
// Media3 HlsRedundantGroup uniqueness (unique STABLE-RENDITION-ID across all
// groups), Apple authoring rules (mandatory CODECS, matching TARGETDURATION,
// aligned segments, uppercase JOC for Atmos), and contract exclusion rules
// (new-play tracks excluded from playable EXT-X-MEDIA entries).
func TestSeparateAudioFixturesMatchContractAndHLSRules(t *testing.T) {
	base := filepath.Join("v1", "fixtures", "separate-audio")
	var index struct {
		Cases []struct {
			Name                     string   `json:"name"`
			Profile                  string   `json:"profile"`
			Request                  string   `json:"request"`
			Response                 string   `json:"response"`
			MasterPlaylist           string   `json:"masterPlaylist"`
			MediaPlaylists           []string `json:"mediaPlaylists"`
			ExpectedAudioGroups      []string `json:"expectedAudioGroups"`
			ExpectedExcludedTrackIDs []string `json:"expectedExcludedTrackIds"`
		} `json:"cases"`
	}
	data, err := os.ReadFile(filepath.Join(base, "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.Cases) != 5 {
		t.Fatalf("cases.json has %d cases, want 5", len(index.Cases))
	}

	for _, tc := range index.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			reqBytes, err := os.ReadFile(filepath.Join(base, tc.Request))
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				Device playback.Device `json:"device"`
			}
			if err := json.Unmarshal(reqBytes, &req); err != nil {
				t.Fatalf("decode %s: %v", tc.Request, err)
			}

			respBytes, err := os.ReadFile(filepath.Join(base, tc.Response))
			if err != nil {
				t.Fatal(err)
			}
			var resp playAnswer
			if err := json.Unmarshal(respBytes, &resp); err != nil {
				t.Fatalf("decode %s: %v", tc.Response, err)
			}

			rawResp := map[string]any{}
			if err := json.Unmarshal(respBytes, &rawResp); err != nil {
				t.Fatal(err)
			}
			if tc.Name == "undeclared" {
				if req.Device.HLS != nil && req.Device.HLS.SeparateAudio {
					t.Error("undeclared request unexpectedly set device.hls.separateAudio")
				}
				if _, hasSelected := rawResp["selectedAudioTrackId"]; hasSelected {
					t.Error("undeclared response unexpectedly added selectedAudioTrackId")
				}
				for i, raw := range rawResp["audio"].([]any) {
					entry := raw.(map[string]any)
					if entry["delivery"] == "separate-stream" {
						t.Errorf("undeclared audio[%d] unexpectedly uses separate-stream", i)
					}
					for _, field := range []string{"hlsRenditionId", "hlsRenditions", "groupId", "name", "codec", "channels", "switch"} {
						if _, present := entry[field]; present {
							t.Errorf("undeclared audio[%d] leaked new field %s", i, field)
						}
					}
				}
			} else if req.Device.HLS == nil || !req.Device.HLS.SeparateAudio {
				t.Errorf("%s request must set device.hls.separateAudio=true", tc.Name)
			}

			if tc.Name == "combined-fallback" {
				for i, raw := range rawResp["audio"].([]any) {
					entry := raw.(map[string]any)
					if entry["delivery"] == "separate-stream" {
						t.Errorf("combined-fallback audio[%d] unexpectedly uses separate-stream", i)
					}
					for _, field := range []string{"hlsRenditionId", "hlsRenditions", "groupId", "name", "codec", "channels"} {
						if _, present := entry[field]; present {
							t.Errorf("combined-fallback audio[%d] leaked separate-stream field %s", i, field)
						}
					}
				}
			}

			master := parseMasterPlaylist(t, filepath.Join(base, tc.MasterPlaylist))
			if master.Version != 7 || !master.IndependentSegments {
				t.Errorf("master version=%d independent=%v, want 7 and true", master.Version, master.IndependentSegments)
			}
			if resp.StreamStartMs != nil {
				wantOffset := resp.StartMs - *resp.StreamStartMs
				if wantOffset > 0 {
					if !master.HasStart || math.Abs(master.StartOffset-float64(wantOffset)/1000) > 0.001 || master.StartPrecise != "YES" {
						t.Errorf("EXT-X-START offset=%v precise=%q (has=%v), want %.3f YES",
							master.StartOffset, master.StartPrecise, master.HasStart, float64(wantOffset)/1000)
					}
				} else if master.HasStart {
					t.Errorf("unexpected EXT-X-START when startMs=%d streamStartMs=%d", resp.StartMs, *resp.StreamStartMs)
				}
			}

			if len(tc.ExpectedAudioGroups) == 0 {
				if len(master.Media) != 0 {
					t.Errorf("expected no EXT-X-MEDIA entries, got %+v", master.Media)
				}
				if len(master.Variants) != 1 || master.Variants[0].URI != "p/index.m3u8" {
					t.Errorf("combined master variants = %+v, want single p/index.m3u8", master.Variants)
				}
				// Still validate combined VOD media playlist(s).
				for _, rel := range tc.MediaPlaylists {
					mp := parseMediaPlaylist(t, filepath.Join(base, rel))
					if mp.PlaylistType != "VOD" || mp.Version != 7 || mp.MediaSequence != 0 ||
						!mp.IndependentSegments || mp.MapURI != "init.mp4" || !mp.HasEndList || len(mp.Segments) == 0 {
						t.Errorf("%s invalid VOD header/footer: %+v", rel, mp)
					}
					for _, seg := range mp.Segments {
						if int(math.Ceil(seg.Duration)) > mp.TargetDuration {
							t.Errorf("%s segment %s duration %.6f exceeds TARGETDURATION %d", rel, seg.URI, seg.Duration, mp.TargetDuration)
						}
					}
				}
				return
			}

			// Validate global STABLE-RENDITION-ID uniqueness, per-group rules,
			// codec purity per GROUP-ID, and excluded new-play tracks.
			seenStableIDs := map[string]bool{}
			mediaByStableID := map[string]hlsMediaEntry{}
			groupNames := map[string]map[string]bool{}
			groupDefaults := map[string]int{}
			groupCounts := map[string]int{}
			groupURIs := map[string]bool{}
			groupMembers := map[string]map[string]hlsMediaEntry{}
			hasJOC := false

			for _, entry := range master.Media {
				if entry.Type != "AUDIO" {
					t.Errorf("unexpected EXT-X-MEDIA TYPE=%q", entry.Type)
				}
				if entry.StableRenditionID == "" || !stableIDPattern.MatchString(entry.StableRenditionID) {
					t.Errorf("invalid STABLE-RENDITION-ID %q", entry.StableRenditionID)
				}
				if seenStableIDs[entry.StableRenditionID] {
					t.Errorf("duplicate STABLE-RENDITION-ID %q across playlist (violates Media3 HlsRedundantGroup uniqueness)", entry.StableRenditionID)
				}
				seenStableIDs[entry.StableRenditionID] = true
				mediaByStableID[entry.StableRenditionID] = entry

				if entry.GroupID == "" || entry.Name == "" {
					t.Errorf("EXT-X-MEDIA missing GROUP-ID or NAME: %+v", entry)
				}
				if !bcp47Pattern.MatchString(entry.Language) || entry.Language == "eng" || entry.Language == "fra" {
					t.Errorf("EXT-X-MEDIA %q has missing, malformed, or non-BCP-47 LANGUAGE %q", entry.StableRenditionID, entry.Language)
				}
				if groupNames[entry.GroupID] == nil {
					groupNames[entry.GroupID] = map[string]bool{}
					groupMembers[entry.GroupID] = map[string]hlsMediaEntry{}
				}
				if groupNames[entry.GroupID][entry.Name] {
					t.Errorf("duplicate NAME %q in GROUP-ID %q", entry.Name, entry.GroupID)
				}
				groupNames[entry.GroupID][entry.Name] = true
				groupMembers[entry.GroupID][entry.Name] = entry
				groupCounts[entry.GroupID]++

				if entry.Default == "YES" {
					groupDefaults[entry.GroupID]++
					if entry.Autoselect != "YES" {
						t.Errorf("DEFAULT=YES requires AUTOSELECT=YES on %q", entry.StableRenditionID)
					}
				}
				if strings.Contains(strings.ToLower(entry.Name), "commentary") && entry.Autoselect != "NO" {
					t.Errorf("commentary track %q must set AUTOSELECT=NO", entry.Name)
				}
				if strings.Contains(strings.ToLower(entry.Name), "audio description") {
					if entry.Autoselect != "YES" {
						t.Errorf("audio description track %q must set AUTOSELECT=YES (Apple rule 2.13)", entry.Name)
					}
					if entry.Characteristics != "public.accessibility.describes-video" {
						t.Errorf("audio description track %q missing describes-video CHARACTERISTICS", entry.Name)
					}
				}
				if strings.Contains(strings.ToLower(entry.Channels), "joc") && !strings.Contains(entry.Channels, "JOC") {
					t.Errorf("CHANNELS %q must use uppercase JOC", entry.Channels)
				}
				if strings.Contains(entry.Channels, "/JOC") {
					hasJOC = true
				}
				streamDir := strings.TrimSuffix(entry.URI, "/index.m3u8")
				if !streamNamePattern.MatchString(streamDir) || streamDir == "p" || streamDir == "v" {
					t.Errorf("audio URI %q does not use a<n>/index.m3u8 stream name", entry.URI)
				}
				if groupURIs[entry.URI] {
					t.Errorf("duplicate audio playlist URI %q", entry.URI)
				}
				groupURIs[entry.URI] = true

				for _, excluded := range tc.ExpectedExcludedTrackIDs {
					if strings.HasPrefix(entry.StableRenditionID, excluded) {
						t.Errorf("excluded new-play track %s appeared in EXT-X-MEDIA: %+v", excluded, entry)
					}
				}
			}
			if tc.Name == "apple" && !hasJOC {
				t.Error("apple fixture missing E-AC-3 JOC (CHANNELS=\"16/JOC\") Atmos rendition")
			}

			// Every declared GROUP-ID must match expected groups and satisfy RFC 8216bis
			// section 4.4.6.1.1: parallel groups carry identical member attributes
			// (NAME, LANGUAGE, DEFAULT, AUTOSELECT, CHARACTERISTICS).
			for group := range groupCounts {
				if !slices.Contains(tc.ExpectedAudioGroups, group) {
					t.Errorf("unexpected audio group %q in main.m3u8", group)
				}
			}
			for _, group := range tc.ExpectedAudioGroups {
				if groupCounts[group] == 0 {
					t.Errorf("missing expected audio group %q", group)
				}
				if groupDefaults[group] != 1 {
					t.Errorf("audio group %q has %d DEFAULT=YES entries, want 1", group, groupDefaults[group])
				}
			}
			refGroupName := tc.ExpectedAudioGroups[0]
			refMembers := groupMembers[refGroupName]
			for _, group := range tc.ExpectedAudioGroups[1:] {
				if groupCounts[group] != len(refMembers) {
					t.Errorf("audio group %q has %d tracks, want %d to match %q", group, groupCounts[group], len(refMembers), refGroupName)
				}
				for name, refEntry := range refMembers {
					other, ok := groupMembers[group][name]
					if !ok {
						t.Errorf("parallel group %q missing member NAME %q present in %q", group, name, refGroupName)
						continue
					}
					if other.Language != refEntry.Language || other.Default != refEntry.Default ||
						other.Autoselect != refEntry.Autoselect || other.Characteristics != refEntry.Characteristics {
						t.Errorf("parallel group %q member %q attributes (%s,%s,%s,%s) != %q (%s,%s,%s,%s)",
							group, name, other.Language, other.Default, other.Autoselect, other.Characteristics,
							refGroupName, refEntry.Language, refEntry.Default, refEntry.Autoselect, refEntry.Characteristics)
					}
				}
			}

			// Each EXT-X-STREAM-INF variant declares mandatory CODECS, pairs with a
			// declared audio GROUP-ID and distinct audio codec, and points to v/index.m3u8.
			// Check AUDIO <-> GROUP-ID in both directions.
			groupCodecs := map[string]string{}
			referencedGroups := map[string]bool{}
			for _, variant := range master.Variants {
				if variant.URI != "v/index.m3u8" {
					t.Errorf("separate-audio variant URI = %q, want v/index.m3u8", variant.URI)
				}
				if variant.Codecs == "" || variant.Audio == "" {
					t.Errorf("variant missing CODECS or AUDIO: %+v", variant)
				}
				if groupCounts[variant.Audio] == 0 {
					t.Errorf("variant AUDIO=%q references undeclared GROUP-ID", variant.Audio)
				}
				referencedGroups[variant.Audio] = true
				ac := audioCodecOfVariant(variant.Codecs)
				if ac == "" {
					t.Errorf("variant CODECS %q missing audio codec", variant.Codecs)
				}
				if prev, exists := groupCodecs[variant.Audio]; exists && prev != ac {
					t.Errorf("GROUP-ID %q mixes incompatible audio codecs %q and %q", variant.Audio, prev, ac)
				}
				for otherGroup, otherCodec := range groupCodecs {
					if otherGroup != variant.Audio && otherCodec == ac {
						t.Errorf("duplicate codec %q across groups %q and %q", ac, otherGroup, variant.Audio)
					}
				}
				groupCodecs[variant.Audio] = ac
			}
			for group := range groupCounts {
				if !referencedGroups[group] {
					t.Errorf("declared audio GROUP-ID %q is not referenced by any EXT-X-STREAM-INF", group)
				}
			}

			// Match Playback.audio[].hlsRenditions[] bidirectionally against every
			// EXT-X-MEDIA entry across all codec groups so no STABLE-RENDITION-ID is orphaned.
			mappedStableIDs := map[string]string{}
			for _, track := range resp.Audio {
				if track.Delivery == "separate-stream" {
					if track.FileOrder != nil {
						t.Errorf("separate-stream track %s has non-nil fileOrder", track.TrackID)
					}
					if track.Switch != "in-session" {
						t.Errorf("separate-stream track %s switch=%q, want in-session", track.TrackID, track.Switch)
					}
					if track.Codec == "" || track.Channels <= 0 || track.GroupID == "" || track.Name == "" || track.HLSRenditionID == "" {
						t.Errorf("separate-stream track %s missing metadata: %+v", track.TrackID, track)
					}
					if len(track.HLSRenditions) == 0 {
						t.Errorf("separate-stream track %s missing hlsRenditions", track.TrackID)
					}
					primaryMatched := false
					for _, r := range track.HLSRenditions {
						if r.HLSRenditionID == "" || r.GroupID == "" || r.Name == "" || r.Codec == "" || r.Channels <= 0 {
							t.Errorf("track %s has incomplete hlsRenditions entry: %+v", track.TrackID, r)
							continue
						}
						if prev, dup := mappedStableIDs[r.HLSRenditionID]; dup {
							t.Errorf("duplicate hlsRenditionId %q across tracks %s and %s", r.HLSRenditionID, prev, track.TrackID)
						}
						mappedStableIDs[r.HLSRenditionID] = track.TrackID
						entry, ok := mediaByStableID[r.HLSRenditionID]
						if !ok {
							t.Errorf("track %s hlsRenditions entry %q not found in main.m3u8", track.TrackID, r.HLSRenditionID)
							continue
						}
						if entry.GroupID != r.GroupID || entry.Name != r.Name {
							t.Errorf("track %s rendition %q mismatch with main.m3u8: json=(%q,%q) hls=(%q,%q)",
								track.TrackID, r.HLSRenditionID, r.GroupID, r.Name, entry.GroupID, entry.Name)
						}
						if !strings.HasSuffix(entry.Channels, "/JOC") && entry.Channels != strconv.Itoa(r.Channels) {
							t.Errorf("track %s rendition %q CHANNELS mismatch: json=%d hls=%q",
								track.TrackID, r.HLSRenditionID, r.Channels, entry.Channels)
						}
						if wantCodec, ok := groupCodecs[r.GroupID]; ok {
							codecMatch := (r.Codec == "aac" && wantCodec == "mp4a.40.2") ||
								(r.Codec == "eac3" && wantCodec == "ec-3") ||
								(r.Codec == "ac3" && wantCodec == "ac-3")
							if !codecMatch {
								t.Errorf("track %s rendition %q codec %q does not match group %q (%q)",
									track.TrackID, r.HLSRenditionID, r.Codec, r.GroupID, wantCodec)
							}
						}
						if r.HLSRenditionID == track.HLSRenditionID &&
							r.GroupID == track.GroupID &&
							r.Name == track.Name &&
							r.Codec == track.Codec &&
							r.Channels == track.Channels {
							primaryMatched = true
						}
					}
					if !primaryMatched {
						t.Errorf("separate-stream track %s primary fields do not match any entry in hlsRenditions", track.TrackID)
					}
				} else if track.Delivery == "unavailable" && track.Switch == "new-play" {
					if len(track.HLSRenditions) != 0 {
						t.Errorf("new-play track %s must not carry hlsRenditions: %+v", track.TrackID, track.HLSRenditions)
					}
					for stableID := range mediaByStableID {
						if strings.HasPrefix(stableID, track.TrackID) {
							t.Errorf("new-play track %s must not appear in main.m3u8 (found %s)", track.TrackID, stableID)
						}
					}
				}
			}
			for stableID, entry := range mediaByStableID {
				trackID, ok := mappedStableIDs[stableID]
				if !ok {
					t.Errorf("orphaned EXT-X-MEDIA STABLE-RENDITION-ID %q (GROUP-ID=%q) has no mapping in Playback.audio[].hlsRenditions",
						stableID, entry.GroupID)
					continue
				}
				if entry.Default == "YES" && resp.SelectedAudioTrackID != "" && trackID != resp.SelectedAudioTrackID {
					t.Errorf("GROUP-ID %q DEFAULT=YES points to track %s, want selectedAudioTrackId %s",
						entry.GroupID, trackID, resp.SelectedAudioTrackID)
				}
			}
			for _, track := range resp.Audio {
				if track.TrackID == resp.SelectedAudioTrackID && track.Delivery == "separate-stream" {
					if track.Codec != resp.How.Sound.Codec || track.Channels != resp.How.Sound.Channels {
						t.Errorf("selected track %s primary (codec=%q,ch=%d) != how.sound (codec=%q,ch=%d)",
							track.TrackID, track.Codec, track.Channels, resp.How.Sound.Codec, resp.How.Sound.Channels)
					}
				}
			}

			// All media playlists must be complete VOD, match EXT-X-TARGETDURATION,
			// have identical segment counts, and align both individual durations and
			// cumulative segment boundaries within one audio frame.
			var ref parsedMediaPlaylist
			var refBounds []float64
			for i, rel := range tc.MediaPlaylists {
				mp := parseMediaPlaylist(t, filepath.Join(base, rel))
				if mp.PlaylistType != "VOD" || mp.Version != 7 || mp.MediaSequence != 0 ||
					!mp.IndependentSegments || mp.MapURI != "init.mp4" || !mp.HasEndList {
					t.Errorf("%s invalid VOD header/footer: %+v", rel, mp)
				}
				for _, seg := range mp.Segments {
					if int(math.Ceil(seg.Duration)) > mp.TargetDuration {
						t.Errorf("%s segment %s duration %.6f exceeds TARGETDURATION %d", rel, seg.URI, seg.Duration, mp.TargetDuration)
					}
				}
				if i == 0 {
					ref = mp
					cum := 0.0
					for _, seg := range mp.Segments {
						cum += seg.Duration
						refBounds = append(refBounds, cum)
					}
					continue
				}
				if mp.TargetDuration != ref.TargetDuration {
					t.Errorf("%s TARGETDURATION=%d, want %d matching %s", rel, mp.TargetDuration, ref.TargetDuration, tc.MediaPlaylists[0])
				}
				if len(mp.Segments) != len(ref.Segments) {
					t.Fatalf("%s has %d segments, want %d", rel, len(mp.Segments), len(ref.Segments))
				}
				cum := 0.0
				for s := range mp.Segments {
					if diff := math.Abs(mp.Segments[s].Duration - ref.Segments[s].Duration); diff > 0.022 {
						t.Errorf("%s segment %d duration %.6f differs from video %.6f by %.6fs (> one audio frame)",
							rel, s, mp.Segments[s].Duration, ref.Segments[s].Duration, diff)
					}
					cum += mp.Segments[s].Duration
					if drift := math.Abs(cum - refBounds[s]); drift > 0.022 {
						t.Errorf("%s segment %d cumulative boundary %.6f differs from video %.6f by %.6fs (> one audio frame)",
							rel, s, cum, refBounds[s], drift)
					}
				}
			}
		})
	}

	// Verify switch reporting and refusal fixtures match published schemas/reasons.
	t.Run("switch-and-refusals", func(t *testing.T) {
		var swReq struct {
			PositionMs     *int64 `json:"positionMs"`
			Paused         bool   `json:"paused"`
			AudioTrackID   string `json:"audioTrackId"`
			HLSRenditionID string `json:"hlsRenditionId"`
		}
		raw, err := os.ReadFile(filepath.Join(base, "switch-report-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &swReq); err != nil || swReq.PositionMs == nil || swReq.AudioTrackID == "" || swReq.HLSRenditionID == "" {
			t.Fatalf("invalid switch-report-request.json: %+v (%v)", swReq, err)
		}
		var swDel playback.PlaybackDelivery
		raw, err = os.ReadFile(filepath.Join(base, "switch-delivery-response.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &swDel); err != nil || swDel.Revision < 1 || swDel.SelectedAudioTrackID == "" {
			t.Fatalf("invalid switch-delivery-response.json: %+v (%v)", swDel, err)
		}
		for _, ref := range []struct {
			file       string
			status     int
			reason     string
			action     string
			retryAfter bool
		}{
			{"refusal-segment-retry-later.json", 503, "unavailable", "retry", true},
			{"refusal-playback-ended.json", 410, "playback-ended", "play-again", false},
			{"refusal-stream-not-offered.json", 404, "not-offered", "ask-operator", false},
		} {
			var parsed struct {
				Status  int               `json:"status"`
				Headers map[string]string `json:"headers"`
				Body    struct {
					Service string `json:"service"`
					Reason  string `json:"reason"`
					Action  string `json:"action"`
				} `json:"body"`
			}
			b, err := os.ReadFile(filepath.Join(base, ref.file))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed.Status != ref.status || parsed.Body.Service != "jellyscale" ||
				parsed.Body.Reason != ref.reason || parsed.Body.Action != ref.action {
				t.Errorf("%s = %+v, want status %d %s/%s", ref.file, parsed, ref.status, ref.reason, ref.action)
			}
			if ref.retryAfter && parsed.Headers["Retry-After"] == "" {
				t.Errorf("%s missing Retry-After header", ref.file)
			}
		}
	})
}
