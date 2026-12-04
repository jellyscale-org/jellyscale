//go:build integration

package playback_test

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Criterion 1. A film the device plays is sent as it is, its own bytes, whole and
// by ranges, at the server's own address with no redirect, from object storage
// as from local disk, with the type its extension names.
func TestTheLinkSendsTheFilmsOwnBytesFromDiskAndObjectStorage(t *testing.T) {
	films := map[string]struct {
		key, mimeType string
		content       []byte
	}{
		"Mkv Tide":  {"Mkv Tide (2004).mkv", "video/x-matroska", clip(t, ".mkv", "red", 180)},
		"Webm Tide": {"Webm Tide (2004).webm", "video/webm", made(t, ".webm", "-f", "lavfi", "-i", "color=c=green:size=320x180:rate=24:duration=2", "-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libsvtav1", "-c:a", "libopus")},
		"Mp4 Tide":  {"Mp4 Tide (2004).mp4", "video/mp4", clip(t, ".mp4", "blue", 180)},
		"Mov Tide":  {"Mov Tide (2004).mov", "video/quicktime", clip(t, ".mov", "yellow", 180)},
	}
	places := map[string]rigOption{
		"disk":      withSeams(),
		"seaweedfs": inObjectStorage("seaweedfs"),
		"garage":    inObjectStorage("garage"),
	}
	for place, option := range places {
		t.Run(place, func(t *testing.T) {
			deploy := newRig(t, option).start()
			for _, film := range films {
				deploy.put(film.key, film.content)
			}
			deploy.scan()
			deploy.awaitReading()
			for name, film := range films {
				started := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID(name), "device": phone()})
				extension := film.key[strings.LastIndex(film.key, "."):]
				if !strings.HasSuffix(started.Link, "/film"+extension) {
					t.Errorf("%s: the link %q does not end in the file's extension", name, started.Link)
				}
				wantSentAsItIs(t, name, deploy.base, started.Link, film.content, film.mimeType)
			}
		})
	}
}

// wantSentAsItIs fails unless the link answers the content, whole and by
// ranges, as a player needs it.
func wantSentAsItIs(t *testing.T, name, base, link string, content []byte, mimeType string) {
	t.Helper()
	size := len(content)
	whole := fetch(t, base, link, nil)
	if whole.status != http.StatusOK || digest(whole.body) != digest(content) {
		t.Errorf("%s: the whole film: status %d, %d bytes; want 200 and the file's own %d bytes", name, whole.status, len(whole.body), size)
	}
	wantHeaders := map[string]string{
		"Content-Type":           mimeType,
		"Accept-Ranges":          "bytes",
		"Cache-Control":          "private, no-store",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"Location":               "",
		"Set-Cookie":             "",
	}
	for header, want := range wantHeaders {
		if got := whole.header.Get(header); got != want {
			t.Errorf("%s: %s is %q, want %q", name, header, got, want)
		}
	}
	etag := whole.header.Get("ETag")
	if !strings.HasPrefix(etag, `"`) {
		t.Errorf("%s: ETag %q, want a strong one", name, etag)
	}

	part := fetch(t, base, link, map[string]string{"Range": "bytes=100-1099"})
	if part.status != http.StatusPartialContent || !bytes.Equal(part.body, content[100:1100]) ||
		part.header.Get("Content-Range") != fmt.Sprintf("bytes 100-1099/%d", size) {
		t.Errorf("%s: a range: status %d, %d bytes, Content-Range %q; want 206 and those bytes", name, part.status, len(part.body), part.header.Get("Content-Range"))
	}
	head := fetchWith(t, http.MethodHead, base, link, nil)
	if head.status != http.StatusOK || head.header.Get("Content-Length") != fmt.Sprint(size) || len(head.body) != 0 {
		t.Errorf("%s: HEAD: status %d, Content-Length %q, %d bytes of body", name, head.status, head.header.Get("Content-Length"), len(head.body))
	}
	stale := fetch(t, base, link, map[string]string{"Range": "bytes=0-9", "If-Range": `"another"`})
	if stale.status != http.StatusOK || len(stale.body) != size {
		t.Errorf("%s: a range if another version: status %d, %d bytes; want the whole film", name, stale.status, len(stale.body))
	}
	many := fetch(t, base, link, map[string]string{"Range": "bytes=0-0,2-2,4-4,6-6,8-8,10-10,12-12,14-14,16-16"})
	if many.status != http.StatusOK || len(many.body) != size {
		t.Errorf("%s: nine ranges: status %d, %d bytes; want the whole film", name, many.status, len(many.body))
	}
	past := fetch(t, base, link, map[string]string{"Range": fmt.Sprintf("bytes=%d-", size)})
	wantRefused(t, name+": a range past the end", past, http.StatusRequestedRangeNotSatisfiable, "invalid-range", "update-app")
	if got := past.header.Get("Content-Range"); got != fmt.Sprintf("bytes */%d", size) {
		t.Errorf("%s: a range past the end: Content-Range %q", name, got)
	}
}

// Criterion 3. A link opens its one playback with nothing but itself; a
// credential, a cookie or a page key sent with it is neither needed nor used, and
// another device's sign-in opens nothing for a playback that has ended. An
// unknown link, another extension and the playback's own id are refused alike,
// and no log carries the link.
func TestTheLinkWorksWithOnlyWhatItCarries(t *testing.T) {
	own, other := clip(t, ".mkv", "red", 180), clip(t, ".mkv", "green", 180)
	deploy := started(t, map[string][]byte{"Own Tide (2004).mkv": own, "Other Tide (2004).mkv": other})
	second := deploy.signIn()
	mine := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Own Tide"), "device": phone()})
	theirs := deploy.played(second, map[string]any{"titleId": deploy.filmID("Other Tide"), "device": phone()})
	sentWith := map[string]string{
		"Authorization":       "Bearer " + second,
		"Cookie":              "__Host-jellyscale=" + second + "; jellyscale=" + second,
		"Jellyscale-Page-Key": randomToken(t),
	}

	for what, headers := range map[string]map[string]string{"nothing": nil, "another device's sign-in": sentWith} {
		got := fetch(t, deploy.base, mine.Link, headers)
		if got.status != http.StatusOK || digest(got.body) != digest(own) {
			t.Errorf("the link with %s: status %d; want 200 and its own film", what, got.status)
		}
	}
	if got := fetch(t, deploy.base, theirs.Link, nil); got.status != http.StatusOK || digest(got.body) != digest(other) {
		t.Errorf("the other playback's link: status %d; want its own film", got.status)
	}
	secret := secretOf(t, mine.Link)
	for what, link := range map[string]string{
		"an unknown link":        unknownLink(t),
		"another extension":      strings.TrimSuffix(mine.Link, ".mkv") + ".mp4",
		"the playback's own id":  "/api/stream/v1/playbacks/" + mine.ID + "/film.mkv",
		"the secret in a header": "/api/stream/v1/playbacks/" + randomToken(t) + "/film.mkv",
	} {
		headers := map[string]string{}
		if what == "the secret in a header" {
			headers["Authorization"] = "Bearer " + secret
		}
		wantRefused(t, what, fetch(t, deploy.base, link, headers), http.StatusGone, "playback-ended", "play-again")
	}

	deploy.signOut(deploy.credential)
	waitForRefusal(t, deploy.base, mine.Link)
	wantRefused(t, "a signed-out device's link with another device's sign-in", fetch(t, deploy.base, mine.Link, sentWith),
		http.StatusGone, "playback-ended", "play-again")
	if logs := deploy.logs(); strings.Contains(logs, secret) {
		t.Error("a role's log carries the link's secret")
	}
}

// waitForRefusal waits until base refuses the link as ended, as it must within
// seconds of the end.
func waitForRefusal(t *testing.T, base, link string) {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for {
		got := fetch(t, base, link, map[string]string{"Range": "bytes=0-0"})
		if got.status == http.StatusGone {
			wantRefused(t, "the ended playback's link", got, http.StatusGone, "playback-ended", "play-again")
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the link was still answered %d after %v", got.status, hangBound)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
