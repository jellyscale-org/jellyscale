package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// separateStreams serves a playback whose picture is v/ and whose sound is listed beside it, and records what was
// asked for. The first segment holds 50 ms, so anything that keeps the second away for longer is a stall.
func separateStreams(t *testing.T, override func(w http.ResponseWriter, path string) bool) (consumeResult, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/s/")
		mu.Lock()
		asked = append(asked, path)
		mu.Unlock()
		if override != nil && override(w, path) {
			return
		}
		switch {
		case path == "main.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"other\",NAME=\"English\",DEFAULT=YES,URI=\"a2/index.m3u8\"\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"Spanish\",DEFAULT=NO,URI=\"a1/index.m3u8\"\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"English\",DEFAULT=YES,URI=\"a0/index.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=4000000,AUDIO=\"aac\"\nv/index.m3u8\n"))
		case strings.HasSuffix(path, "index.m3u8"):
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"init.mp4\"\n" +
				"#EXTINF:0.05,\nseg0.m4s\n#EXTINF:10,\nseg1.m4s\n#EXT-X-ENDLIST\n"))
		default:
			_, _ = w.Write(make([]byte, 100))
		}
	}))
	t.Cleanup(srv.Close)
	runner := &benchmarkRunner{
		opt: benchmarkOptions{Target: srv.URL, RequestTimeout: 5 * time.Second, SustainDuration: 5 * time.Second,
			BufferSeconds: 30, MaxRetries: 2, RetryBudget: 2 * time.Second},
		httpClient: srv.Client(),
	}
	res := runner.consumePlayback(context.Background(), "", playResponse{ID: "p", Delivery: "hls", Link: "/s/main.m3u8"},
		time.Now(), 1, consumeHooks{SkipReport: true})
	return res, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return asked
	}
}

func TestTheChosenSoundIsDownloadedBesideThePicture(t *testing.T) {
	res, asked := separateStreams(t, nil)
	if res.FatalErr != nil {
		t.Fatal(res.FatalErr)
	}
	got := strings.Join(asked(), " ")
	for _, want := range []string{"a0/index.m3u8", "a0/init.mp4", "a0/seg0.m4s", "a0/seg1.m4s", "v/seg1.m4s"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s was not asked for: %s", want, got)
		}
	}
	if strings.Contains(got, "a1/") || strings.Contains(got, "a2/") {
		t.Errorf("a sound that was not chosen was asked for: %s", got)
	}
	// Two inits and four segments of 100 bytes.
	if res.Sustained.BytesFetched != 600 || res.Sustained.SegmentCount != 2 {
		t.Errorf("bytes = %d, segments = %d; want 600 and 2", res.Sustained.BytesFetched, res.Sustained.SegmentCount)
	}
}

func TestALateSoundSegmentIsAStall(t *testing.T) {
	res, _ := separateStreams(t, func(_ http.ResponseWriter, path string) bool {
		if path == "a0/seg1.m4s" {
			<-time.After(500 * time.Millisecond) // a slow server, ten times what is buffered
		}
		return false
	})
	if res.FatalErr != nil {
		t.Fatal(res.FatalErr)
	}
	if res.Stalls.Count == 0 {
		t.Error("the picture arrived and the sound did not, and no stall was counted")
	}
}

func TestAMoveSeenOnTheSoundIsFollowedToTheCombinedStream(t *testing.T) {
	var mu sync.Mutex
	moved := false
	res, asked := separateStreams(t, func(w http.ResponseWriter, path string) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case path == "a0/seg1.m4s":
			moved = true
			w.WriteHeader(http.StatusConflict)
		case path == "main.m3u8" && moved:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\np1/index.m3u8\n"))
		default:
			return false
		}
		return true
	})
	if res.FatalErr != nil {
		t.Fatal(res.FatalErr)
	}
	got := strings.Join(asked(), " ")
	if !strings.Contains(got, "p1/seg1.m4s") || res.Sustained.StreamMoves != 1 || res.LastSeq != 1 {
		t.Errorf("moves = %d, last segment %d, asked %s; want the combined stream's second segment after one move",
			res.Sustained.StreamMoves, res.LastSeq, got)
	}
}
