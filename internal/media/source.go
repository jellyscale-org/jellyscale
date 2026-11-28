package media

// Source is the playable object behind a media source, with the media and
// asset stores of its library. Streams is the full probed list, subtitles
// included.
type Source struct {
	ID, Key, ETag, Container, StoreURI string
	AssetStoreURI                      string
	Size, RunTimeTicks                 int64
	Streams                            []MediaStream
}
