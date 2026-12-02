//go:build integration

package collection_test

import (
	"os"
	"strings"
	"testing"
)

// probeHold holds each probe of a stand-in that starts after start.
type probeHold struct {
	t   *testing.T
	log string
}

func heldRuns(t *testing.T, log string) probeHold {
	t.Helper()
	hold := probeHold{t, log}
	t.Cleanup(func() { hold.touch(".go") })
	return hold
}

func (hold probeHold) touch(suffix string) {
	hold.t.Helper()
	if err := os.WriteFile(hold.log+suffix, nil, 0o644); err != nil {
		hold.t.Fatal(err)
	}
}

func (hold probeHold) start() { hold.touch(".hold") }

// await waits until that many probes are held.
func (hold probeHold) await(probes int) {
	hold.t.Helper()
	eventually(hold.t, "held probes", func() (bool, string) {
		body, _ := os.ReadFile(hold.log)
		return len(strings.Fields(string(body))) >= probes, string(body)
	})
}

// Long first reads must not keep a film that is already read, and has changed,
// from coming back.
func TestAChangedFilmIsCheckedWhileEveryOtherReaderIsOnAFirstRead(t *testing.T) {
	// Once the file hold is there, each probe notes itself and waits.
	setting, log := ffprobeStandIn(t, `if [ -e "$log.hold" ]; then echo $$ >>"$log"; while [ ! -e "$log.go" ]; do sleep 0.05; done; fi; exec "$real" "$@"`)
	held := heldRuns(t, log)
	deploy := newRig(t)
	films := deploy.disk("films")
	const key = "Known (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn(setting)
	deploy.awaitRead("films", key)
	_, checked := deploy.tokens(key)

	held.start()
	deploy.put("films", "Slow One (2001).mkv", smallFilm(t, ".mkv", "blue"))
	deploy.put("films", "Slow Two (2001).mkv", smallFilm(t, ".mkv", "green"))
	deploy.scan(worker)
	held.await(2)
	restamp(t, films.folder, key)
	deploy.scan(worker)

	deploy.awaitCheckedAnew("films", key, checked)
	if waiting := deploy.number("SELECT count(*) FROM readings WHERE state = 'waiting' AND worker IS NOT NULL"); waiting != 2 {
		t.Errorf("%d first reads are still held; want both", waiting)
	}
}
