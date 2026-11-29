//go:build integration

package collection_test

// What reading asks of object storage, seen by a proxy in front of the store.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"jellyscale/internal/testenv"
)

// storeProxy stands between the server and an object store. It notes every
// request, and answers one itself when refuse says so.
type storeProxy struct {
	mu     sync.Mutex
	seen   []string // "METHOD path".
	refuse func(method, path string, earlier int) bool
}

// count is how many requests of method named a path ending in suffix.
func (proxy *storeProxy) count(method, suffix string) int {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return proxy.countLocked(method, suffix)
}

func (proxy *storeProxy) countLocked(method, suffix string) int {
	total := 0
	for _, line := range proxy.seen {
		if strings.HasPrefix(line, method+" ") && strings.HasSuffix(line, suffix) {
			total++
		}
	}
	return total
}

func (proxy *storeProxy) setRefuse(refuse func(method, path string, earlier int) bool) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	proxy.refuse = refuse
}

// throughProxy declares a films location in the object store started, which the
// server reaches through a proxy. The check writes to the store itself.
func (deploy *rig) throughProxy(name, started string) *storeProxy {
	deploy.t.Helper()
	deploy.objects(name, started)
	target, err := url.Parse(objectStoreNamed(deploy.t, started).endpoint)
	if err != nil {
		deploy.t.Fatal(err)
	}
	proxy := &storeProxy{}
	// The Host header stays as the server signed it.
	forward := &httputil.ReverseProxy{Director: func(request *http.Request) {
		request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
	}}
	front := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		proxy.mu.Lock()
		earlier := proxy.countLocked(request.Method, request.URL.Path)
		proxy.seen = append(proxy.seen, request.Method+" "+request.URL.Path)
		refused := proxy.refuse != nil && proxy.refuse(request.Method, request.URL.Path, earlier)
		proxy.mu.Unlock()
		if refused {
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		forward.ServeHTTP(writer, request)
	}))
	deploy.t.Cleanup(front.Close)
	index := slices.IndexFunc(deploy.lines, func(line string) bool { return strings.HasPrefix(line, "location."+name+".endpoint = ") })
	deploy.lines[index] = "location." + name + ".endpoint = " + front.URL
	return proxy
}

// identityReads is the most requests the scan makes for a file's content identity.
const identityReads = 5

func TestReadingAFilmFromObjectStorageCostsABoundedNumberOfRequests(t *testing.T) {
	attachment := madeText(t, "note.ttf", strings.Repeat("synthetic font ", 2000))
	args := append(picture("320x180", "2"), "-c:v", "libx264", "-preset", "ultrafast")
	for range 400 {
		args = append(args, "-attach", attachment)
	}
	attached := madeFilm(t, ".mkv", append(args, "-metadata:s:t", "mimetype=font/ttf")...)
	chaptered := madeFilm(t, ".mp4", slices.Concat(picture("320x180", "2"),
		[]string{"-f", "ffmetadata", "-i", madeText(t, "chapters.txt", manyChapters(80)), "-map_chapters", "1", "-c:v", "libx264", "-preset", "ultrafast"})...)
	for _, started := range []string{"seaweedfs", "garage"} {
		t.Run(started, func(t *testing.T) {
			deploy := newRig(t)
			proxy := deploy.throughProxy("films", started)
			films := map[string]struct {
				body  []byte
				bound int
			}{
				"Ordinary (2001).mkv": {markedFilm(t, ".mkv"), 128},
				"Fonts (2001).mkv":    {attached, 128},
				"Chapters (2001).mp4": {chaptered, 2128},
			}
			for key, each := range films {
				deploy.put("films", key, each.body)
			}
			worker := deploy.startOn()
			for key, each := range films {
				deploy.awaitRead("films", key)
				asked := proxy.count(http.MethodGet, "/"+key)
				t.Logf("%s: %d GET requests, the scan's included", key, asked)
				if asked == 0 || asked > each.bound+identityReads {
					t.Errorf("%s cost %d GET requests; want between 1 and %d", key, asked, each.bound+identityReads)
				}
			}
			if count := len(deploy.awaitRead("films", "Fonts (2001).mkv").tracks(t).Attachments); count != 400 {
				t.Errorf("%d attachments are stored; want all 400", count)
			}

			before := map[string]int{}
			for key := range films {
				before[key] = proxy.count(http.MethodGet, "/"+key)
			}
			deploy.scan(worker)
			for key := range films {
				if again := proxy.count(http.MethodGet, "/"+key) - before[key]; again != 0 {
					t.Errorf("a rescan of the unchanged %s made %d GET requests; want none", key, again)
				}
			}
		})
	}
}

func TestARefusingStoreIsNeverBlamedOnTheFile(t *testing.T) {
	deploy := newRig(t)
	proxy := deploy.throughProxy("films", "seaweedfs")
	const refusedKey = "Refused (2001).mkv"
	deploy.put("films", refusedKey, smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Served (2001).mkv", smallFilm(t, ".mkv", "blue"))
	// The film is small, so the scan's one request for its identity is let through.
	proxy.setRefuse(func(method, path string, earlier int) bool {
		return method == http.MethodGet && strings.HasSuffix(path, "/"+refusedKey) && earlier >= 1
	})
	deploy.startOn()
	deploy.awaitRead("films", "Served (2001).mkv")
	deploy.reportSays(couldNot(refusedKey, "the store refused access", triedAgain))
	if deploy.number("SELECT count(*) FROM readings WHERE state = 'failed'") != 0 {
		t.Error("a store's refusal was stored as the reading's failure")
	}

	proxy.setRefuse(nil)
	deploy.exec("UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL")
	deploy.awaitRead("films", refusedKey)
}

func TestARefusingStoreForAFileBesideAFilmQueuesNoScan(t *testing.T) {
	deploy := newRig(t)
	proxy := deploy.throughProxy("films", "garage")
	deploy.put("films", "Sided (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Sided (2001).en.srt", sideCue)
	deploy.startOn()
	deploy.awaitRead("films", "Sided (2001).mkv")
	deploy.sidesChecked(1)
	deploy.holdScans()

	proxy.setRefuse(func(method, path string, _ int) bool {
		return strings.HasSuffix(path, ".srt") || method == http.MethodGet && !strings.HasSuffix(path, ".mkv")
	})
	deploy.uncheck("side_files")
	deploy.attemptEnded("side_files", 1)
	deploy.noScanWaits()
	deploy.queuesNoMore("side_files")

	proxy.setRefuse(nil)
	deploy.exec("UPDATE side_files SET retry_at = now() - interval '1 second'")
	deploy.sidesChecked(1)
}

// sameFacts checks that two readings of one film hold the same facts.
func sameFacts(t *testing.T, got, want stored) {
	t.Helper()
	facts := func(found stored) string {
		length := int64(-1)
		if found.LengthMs != nil {
			length = *found.LengthMs
		}
		return fmt.Sprintln(found.Container, length, found.ChaptersJSON, found.Keyframes, found.VideoEnd, found.KeyframeState, found.CueState)
	}
	if facts(got) != facts(want) || !reflect.DeepEqual(got.tracks(t), want.tracks(t)) {
		t.Errorf("the facts differ from a clean read:\n got %s %s\nwant %s %s", facts(got), got.TracksJSON, facts(want), want.TracksJSON)
	}
}

// The store begins to refuse the film the moment a tool starts, so the fault
// falls inside that tool's run, whatever the tool then says and however it exits.
func TestAStoreFaultWhileAToolReadsNeverMarksAGoodFilm(t *testing.T) {
	path := t.TempDir() + "/film.mp4"
	if err := testenv.MakeHDRFilm(path, testenv.HDRFilm{Base: "pq", HDR10Plus: true, Seconds: 3}); err != nil {
		t.Fatal(err)
	}
	const key = "Faulted (2001).mp4"
	clean := newRig(t)
	clean.disk("films")
	clean.put("films", key, fileBytes(t, path))
	clean.startOn()
	want := clean.awaitRead("films", key)

	for _, each := range []struct{ name, call string }{
		{"during the first probe", `*`},
		{"during the HDR10+ frame or video end read", `*-show_frames*|*packet=*`},
	} {
		t.Run(each.name, func(t *testing.T) {
			fault := filepath.Join(t.TempDir(), "fault")
			setting, _ := ffprobeStandIn(t, `case "$*" in `+each.call+`) : >>'`+fault+`';; esac; exec "$real" "$@"`)
			deploy := newRig(t)
			proxy := deploy.throughProxy("films", "seaweedfs")
			deploy.put("films", key, fileBytes(t, path))
			proxy.setRefuse(func(method, asked string, _ int) bool {
				_, err := os.Stat(fault)
				return err == nil && method == http.MethodGet && strings.HasSuffix(asked, "/"+key)
			})
			deploy.startOn(setting)
			deploy.reportSays(couldNot(key, "the store refused access", triedAgain))
			if marked := deploy.number("SELECT count(*) FROM readings WHERE state IN ('failed', 'read')"); marked != 0 {
				t.Errorf("a store fault left %d readings failed or partly read", marked)
			}
			if deploy.number("SELECT count(*) FROM media_sources WHERE reason = 'store-refused'") != 1 {
				t.Error("the copy does not hold the store's reason")
			}

			proxy.setRefuse(nil)
			deploy.exec("UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL")
			deploy.exec("UPDATE readings SET retry_at = now() - interval '1 second' WHERE state = 'waiting'")
			sameFacts(t, deploy.awaitRead("films", key), want)
		})
	}
}

// readThroughProxy reads one film from object storage and returns how many GET
// requests it cost, the scan's included.
func readThroughProxy(t *testing.T, key string, body []byte) (deploy *rig, requests func() int) {
	t.Helper()
	deploy = newRig(t)
	proxy := deploy.throughProxy("films", "seaweedfs")
	deploy.put("films", key, body)
	deploy.startOn()
	return deploy, func() int { return proxy.count(http.MethodGet, "/"+key) }
}

func TestASeekHeadPointingAtHundredsOfPlacesCostsNoMoreThanTheCap(t *testing.T) {
	const key = "Scattered (2001).mkv"
	deploy, requests := readThroughProxy(t, key, manyTagsFarApart(t, 300))
	found := deploy.awaitReading("films", key)
	// Which of our limits is reached first is the build's; it is never damage.
	deploy.reportSays(`(?m)^.*Scattered \(2001\)\.mkv in location films.*(passes jellyscale's limit on requests|can't be checked cheaply.*requests).*$`)
	if found.State != "read" && !(found.State == "failed" && found.Reason == "over-limit") {
		t.Errorf("the film is %q (%q); want read, or failed for our limit", found.State, found.Reason)
	}
	if asked := requests(); asked > 128+identityReads {
		t.Errorf("the film cost %d GET requests; want at most %d", asked, 128+identityReads)
	}
}

func TestAnMP4ChapterTablePastTheLimitIsOurLimitWithoutAReadForEachEntry(t *testing.T) {
	const key = "Crowded (2001).mp4"
	body := madeFilm(t, ".mp4", slices.Concat(picture("64x64", "3"),
		[]string{"-f", "ffmetadata", "-i", madeText(t, "chapters.txt", manyChapters(2001)), "-map_chapters", "1", "-c:v", "libx264", "-preset", "ultrafast"})...)
	deploy, requests := readThroughProxy(t, key, body)
	deploy.expectFailed(key, "over-limit")
	deploy.reportSays(couldNot(key, limitWords("chapters"), untilRaised))
	if asked := requests(); asked > 128+identityReads {
		t.Errorf("the film cost %d GET requests; want at most %d, none of them for one entry each", asked, 128+identityReads)
	}
}
