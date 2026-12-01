package library

// PinnedReadError is a read of a film, asked for at one version, that failed.
// The caller has the copy checked again when the failure says the file changed.
type PinnedReadError struct {
	Source, Version string
	Err             error
}

func (failed *PinnedReadError) Error() string { return "media store: " + failed.Err.Error() }
func (failed *PinnedReadError) Unwrap() error { return failed.Err }
