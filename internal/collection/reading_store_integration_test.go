//go:build integration

package collection_test

// What reading asks of object storage, seen by a proxy in front of the store.

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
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
	deploy.queuesNoMore("side_files")

	proxy.setRefuse(nil)
	deploy.exec("UPDATE side_files SET retry_at = now() - interval '1 second'")
	deploy.sidesChecked(1)
}
