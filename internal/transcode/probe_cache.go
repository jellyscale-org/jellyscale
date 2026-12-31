package transcode

import (
	"container/list"
	"sync"
)

const defaultProbeCacheSize = 256

// probeKey identifies immutable container/stream properties of a source file
// version and whether probing used confined format flags.
type probeKey struct {
	source   string
	etag     string
	confined bool
}

func (k probeKey) cacheable() bool {
	return k.source != "" && k.etag != ""
}

type audioGridKey struct {
	index    int
	codec    string
	channels int
	bitrate  int64
}

type probeTiming struct {
	base          float64
	frameDuration float64
	pinRate       string
	rateChecked   bool
}

type probeStart struct {
	first     float64
	anyPacket bool
}

type probeEntry struct {
	key        probeKey
	hasTiming  bool
	timing     probeTiming
	hasStart   bool
	start      probeStart
	audioGrids map[audioGridKey]int64
}

// probeCache caches invariant per-(source, etag) ffprobe and audio-grid
// results across chunk restarts within a worker. Its zero value is ready to
// use with defaultProbeCacheSize entries and LRU eviction.
type probeCache struct {
	mu      sync.Mutex
	maxSize int
	entries map[probeKey]*list.Element
	order   *list.List
}

func (c *probeCache) limit() int {
	if c.maxSize > 0 {
		return c.maxSize
	}
	return defaultProbeCacheSize
}

func (c *probeCache) lookupLocked(key probeKey) *probeEntry {
	if c.entries == nil {
		return nil
	}
	elem, ok := c.entries[key]
	if !ok {
		return nil
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*probeEntry)
}

func (c *probeCache) ensureLocked(key probeKey) *probeEntry {
	if c.entries == nil {
		c.entries = map[probeKey]*list.Element{}
		c.order = list.New()
	}
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*probeEntry)
	}
	for c.order.Len() >= c.limit() {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*probeEntry).key)
	}
	entry := &probeEntry{key: key}
	c.entries[key] = c.order.PushFront(entry)
	return entry
}

func (c *probeCache) timing(key probeKey, load func() (float64, float64, error)) (base, frameDuration float64, err error) {
	if c != nil && key.cacheable() {
		c.mu.Lock()
		if e := c.lookupLocked(key); e != nil && e.hasTiming {
			t := e.timing
			c.mu.Unlock()
			return t.base, t.frameDuration, nil
		}
		c.mu.Unlock()
	}
	base, frameDuration, err = load()
	if err != nil || c == nil || !key.cacheable() {
		return base, frameDuration, err
	}
	c.mu.Lock()
	e := c.ensureLocked(key)
	// Preserve a rate-checked entry if one already completed concurrently.
	if e.hasTiming && e.timing.rateChecked {
		t := e.timing
		c.mu.Unlock()
		return t.base, t.frameDuration, nil
	}
	e.hasTiming = true
	e.timing = probeTiming{base: base, frameDuration: frameDuration}
	c.mu.Unlock()
	return base, frameDuration, nil
}

func (c *probeCache) timingWithRate(key probeKey, load func() (float64, float64, string, error)) (base, frameDuration float64, pinRate string, err error) {
	if c != nil && key.cacheable() {
		c.mu.Lock()
		if e := c.lookupLocked(key); e != nil && e.hasTiming && e.timing.rateChecked {
			t := e.timing
			c.mu.Unlock()
			return t.base, t.frameDuration, t.pinRate, nil
		}
		c.mu.Unlock()
	}
	base, frameDuration, pinRate, err = load()
	if err != nil || c == nil || !key.cacheable() {
		return base, frameDuration, pinRate, err
	}
	c.mu.Lock()
	e := c.ensureLocked(key)
	e.hasTiming = true
	e.timing = probeTiming{base: base, frameDuration: frameDuration, pinRate: pinRate, rateChecked: true}
	c.mu.Unlock()
	return base, frameDuration, pinRate, nil
}

func (c *probeCache) start(key probeKey, load func() (float64, bool, error)) (first float64, anyPacket bool, err error) {
	if c != nil && key.cacheable() {
		c.mu.Lock()
		if e := c.lookupLocked(key); e != nil && e.hasStart {
			s := e.start
			c.mu.Unlock()
			return s.first, s.anyPacket, nil
		}
		c.mu.Unlock()
	}
	first, anyPacket, err = load()
	if err != nil || c == nil || !key.cacheable() {
		return first, anyPacket, err
	}
	c.mu.Lock()
	e := c.ensureLocked(key)
	e.hasStart = true
	e.start = probeStart{first: first, anyPacket: anyPacket}
	c.mu.Unlock()
	return first, anyPacket, nil
}

func (c *probeCache) audioGrid(key probeKey, gkey audioGridKey, load func() (int64, error)) (grid int64, err error) {
	if c != nil && key.cacheable() {
		c.mu.Lock()
		if e := c.lookupLocked(key); e != nil {
			if cached, ok := e.audioGrids[gkey]; ok {
				c.mu.Unlock()
				return cached, nil
			}
		}
		c.mu.Unlock()
	}
	grid, err = load()
	if err != nil || c == nil || !key.cacheable() {
		return grid, err
	}
	c.mu.Lock()
	e := c.ensureLocked(key)
	if e.audioGrids == nil {
		e.audioGrids = map[audioGridKey]int64{}
	}
	e.audioGrids[gkey] = grid
	c.mu.Unlock()
	return grid, nil
}
