package media

// Peak is how much of a film's file a client must take in at the film's
// heaviest, as the file's own packets or index say. Its zero value says nothing
// was measured: a film whose peak cannot be known is never read as a light one.
type Peak struct {
	// Bps is the heaviest rolling four seconds, [t, t+4s) in decode order, of
	// every track together, in bits per second.
	Bps int64
	// VideoBps is the same of the picture track alone.
	VideoBps int64
	// InitBytes is what a client holds before the first frame: the MP4 moov, or
	// the Matroska header, Info, Tracks and Cues. It is not part of Bps.
	InitBytes int64
	// Exact is true when Bps is the packets' own peak. False, it is a bound the
	// Matroska Cues give: never under the packets' peak, often well over it.
	Exact bool
}

// Measured says whether the file's peak is known at all, and holds together:
// the picture is a part of the whole, and nothing is negative. What it does not
// say is never stored, as a figure that is not there is not a low one.
func (p Peak) Measured() bool {
	return p.Bps > 0 && p.VideoBps >= 0 && p.VideoBps <= p.Bps && p.InitBytes >= 0
}
