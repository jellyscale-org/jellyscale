package transcode

import (
	"testing"
	"time"
)

// A job below real time is the film storage's doing only where a read of the film was in flight for most of the time
// the job could run. An encoder that cannot keep up, or ffmpeg's own pacing, leaves the reader waiting on ffmpeg.
func TestOnlyAJobThatMostlyWaitsOnTheFilmIsHeldByIt(t *testing.T) {
	const tick = 500 * time.Millisecond
	for _, test := range []struct {
		name  string
		ticks int
		read  time.Duration // How long of each tick a read of the film is in flight.
		film  float64       // Seconds of film made in each tick.
		want  string
	}{
		{"slow film", 40, 450 * time.Millisecond, 0.25, "film"},
		{"slow encoder", 40, 10 * time.Millisecond, 0.25, ""},
		{"mixed", 40, 250 * time.Millisecond, 0.25, ""},
		{"paced, so ffmpeg asks for nothing", 40, 0, 0.25, ""},
		{"keeping up", 40, 450 * time.Millisecond, 0.5, ""},
		{"too short to judge", 15, 450 * time.Millisecond, 0.25, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			at := time.Unix(1000, 0)
			read := &readWatch{}
			p := &progress{now: func() time.Time { return at }, began: at}
			p.watch(read)
			film := 0.0
			for range test.ticks {
				if test.read > 0 {
					read.ReadStarted(at)
					at = at.Add(test.read)
					read.ReadFinished(at, test.read)
				}
				at = at.Add(tick - test.read)
				film += test.film
				p.addFilm(film)
			}
			if got := newUploadWatch().slowCause(p); got != test.want {
				t.Errorf("slow cause %q, want %q", got, test.want)
			}
		})
	}
}

// A read that never comes back is waited on up to now, as the job's speed is.
func TestAReadStillInFlightCounts(t *testing.T) {
	at := time.Unix(1000, 0)
	read := &readWatch{}
	p := &progress{now: func() time.Time { return at }, began: at}
	p.watch(read)
	for range 4 {
		at = at.Add(time.Second)
		p.addFilm(at.Sub(time.Unix(1000, 0)).Seconds())
	}
	read.ReadStarted(at)
	at = at.Add(time.Minute)
	if got := newUploadWatch().slowCause(p); got != "film" {
		t.Errorf("slow cause %q, want film", got)
	}
}

// The worker stopping ffmpeg at its lead says nothing of the film, however long a read that was in flight then takes.
func TestAReadThatSpansAPauseIsNotCounted(t *testing.T) {
	at := time.Unix(1000, 0)
	read := &readWatch{}
	p := &progress{now: func() time.Time { return at }, began: at}
	p.watch(read)
	film := 0.0
	run := func() {
		for range 20 {
			at = at.Add(500 * time.Millisecond)
			film += 0.25
			p.addFilm(film)
		}
	}
	run()
	p.pause(true)
	read.ReadStarted(at)
	at = at.Add(time.Minute)
	read.ReadFinished(at, time.Minute)
	p.pause(false)
	run()
	if got := newUploadWatch().slowCause(p); got != "" {
		t.Errorf("slow cause %q, want none", got)
	}
}
