package contract

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"jellyscale/internal/playback"
)

const (
	// lookupSlots is how many links a replica has not accepted it looks up at once.
	lookupSlots = 8
	// lookupWait is how long such a link waits for a slot before it is too busy.
	lookupWait = 10 * time.Second
	// acceptedFor is how long a replica remembers a link it accepted without a
	// request of it.
	acceptedFor = 2 * time.Minute
	// sendsPerPlayback is how many sends one playback has at once on a replica;
	// another ends its oldest.
	sendsPerPlayback = 4
)

var (
	errTooBusy = errors.New("no lookup slot came free")
	// errGaveUp is a client that left, or was evicted, while its link waited.
	errGaveUp = errors.New("the request ended while it waited for a lookup slot")
)

// playbackLinks is what one stream replica keeps about links: which it has
// accepted, so that lookups of unknown links never hold them up; the slots
// those lookups wait for; and each playback's running sends. It keeps no
// answer: every request and every recheck still asks the database.
type playbackLinks struct {
	lookups chan struct{}
	// gate is Dependencies.LinkLookupGate.
	gate func()

	mu       sync.Mutex
	accepted map[[sha256.Size]byte]time.Time // When each was last asked for.
	sends    map[string][]*mediaWriter       // By playback, oldest first.
}

func newPlaybackLinks(gate func()) *playbackLinks {
	return &playbackLinks{
		lookups:  make(chan struct{}, lookupSlots),
		gate:     gate,
		accepted: map[[sha256.Size]byte]time.Time{},
		sends:    map[string][]*mediaWriter{},
	}
}

// open is the playback the link opens, asked of the database. A link this
// replica has accepted asks at once; any other waits for a lookup slot.
func (links *playbackLinks) open(ctx context.Context, service *playback.Service, secret string) (playback.Link, error) {
	hash := sha256.Sum256([]byte(secret))
	if !links.knows(hash) {
		release, err := links.slot(ctx)
		if err != nil {
			return playback.Link{}, err
		}
		defer release()
	}
	return links.recheck(ctx, service, secret)
}

// recheck asks the database whether the link's playback lives, and remembers or
// forgets the link by the answer. It takes no slot.
func (links *playbackLinks) recheck(ctx context.Context, service *playback.Service, secret string) (playback.Link, error) {
	hash := sha256.Sum256([]byte(secret))
	link, err := service.OpenLink(ctx, secret)
	links.mu.Lock()
	defer links.mu.Unlock()
	switch {
	case err == nil:
		links.accepted[hash] = time.Now()
	case errors.Is(err, playback.Ended):
		delete(links.accepted, hash)
	}
	return link, err
}

func (links *playbackLinks) knows(hash [sha256.Size]byte) bool {
	links.mu.Lock()
	defer links.mu.Unlock()
	now := time.Now()
	// Forgetting happens here, so no sweeper runs: the set holds only links of
	// live playbacks, which are few.
	for each, asked := range links.accepted {
		if now.Sub(asked) > acceptedFor {
			delete(links.accepted, each)
		}
	}
	_, known := links.accepted[hash]
	return known
}

// slot waits up to lookupWait for a lookup slot.
func (links *playbackLinks) slot(ctx context.Context) (release func(), err error) {
	timer := time.NewTimer(lookupWait)
	defer timer.Stop()
	select {
	case links.lookups <- struct{}{}:
	case <-timer.C:
		return nil, errTooBusy
	case <-ctx.Done():
		return nil, errGaveUp
	}
	release = func() { <-links.lookups }
	if links.gate != nil {
		links.gate()
	}
	return release, nil
}

// startSend counts a send of the playback, and cuts its oldest when it has more
// than sendsPerPlayback.
func (links *playbackLinks) startSend(playbackID string, send *mediaWriter) {
	links.mu.Lock()
	running := append(links.sends[playbackID], send)
	var oldest *mediaWriter
	if len(running) > sendsPerPlayback {
		oldest, running = running[0], running[1:]
	}
	links.sends[playbackID] = running
	links.mu.Unlock()
	if oldest != nil {
		oldest.cut()
	}
}

// endSend forgets a send that has finished or was cut.
func (links *playbackLinks) endSend(playbackID string, send *mediaWriter) {
	links.mu.Lock()
	defer links.mu.Unlock()
	var running []*mediaWriter
	for _, each := range links.sends[playbackID] {
		if each != send {
			running = append(running, each)
		}
	}
	if len(running) == 0 {
		delete(links.sends, playbackID)
		return
	}
	links.sends[playbackID] = running
}
