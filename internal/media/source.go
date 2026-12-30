package media

// Source is the playable object behind a media source. StoreURI and
// AssetStoreURI are the names of the locations its file and what is made from it
// are in: the file's own, and the one for what the server makes. ETag is the file's version. Streams is the full probed list,
// subtitles included. StartMs is when the file's clock starts, in milliseconds:
// the time its packets carry for the film's first moment.
type Source struct {
	ID, ReadingID, Key, ETag, Container, StoreURI string
	AssetStoreURI                                 string
	Size, RunTimeTicks, StartMs                   int64
	// StartTicks is the container's format.start_time in 100 ns ticks when known;
	// nil on pre-upgrade readings so callers fall back to probing.
	StartTicks *int64
	Streams    []MediaStream
}
