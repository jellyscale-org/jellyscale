package media

// Source is the playable object behind a media source. StoreURI and
// AssetStoreURI are the names of the locations its file and what is made from it
// are in. ETag is the file's version. Streams is the full probed list,
// subtitles included.
type Source struct {
	ID, Key, ETag, Container, StoreURI string
	AssetStoreURI                      string
	Size, RunTimeTicks                 int64
	Streams                            []MediaStream
}
