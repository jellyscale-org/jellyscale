package spec

// The reasons that only jellyscale gives. They label the decision line and its counters and are in no TranscodeReasons: a
// client reads those, and Jellyfin has no name for them.
const (
	// Why a transcode cannot be given: the refusals of PlaybackInfo, and the fallbacks that play the file as it is instead.
	NoWorkerRunning       = "NoWorkerRunning"
	NoWorkerWithFreeCores = "NoWorkerWithFreeCores"
	// NoWorkerHoldsIt: no running worker, and no pair of workers for a
	// shareable re-encode, could hold the job even with nothing else on them,
	// so Play says machines-too-slow rather than busy.
	NoWorkerHoldsIt = "NoWorkerHoldsIt"
	// NoWorkerWithFreeMemory and NoWorkerWithFreeScratch: a worker could hold the job empty, but the jobs it holds
	// leave too little of its memory or scratch budget, so Play says machines-busy.
	NoWorkerWithFreeMemory  = "NoWorkerWithFreeMemory"
	NoWorkerWithFreeScratch = "NoWorkerWithFreeScratch"
	// NoWorkerHasTheMemory and NoWorkerHasTheScratch: no worker's budget holds the job even with nothing on it, which
	// waiting does not change.
	NoWorkerHasTheMemory  = "NoWorkerHasTheMemory"
	NoWorkerHasTheScratch = "NoWorkerHasTheScratch"
	// JobNotPriced: the job's memory or scratch cannot be priced from its spec, so it is refused, never admitted.
	JobNotPriced                = "JobNotPriced"
	StoreCannotKeepUp           = "StoreCannotKeepUp"
	TranscodeStoreMismatch      = "TranscodeStoreMismatch"
	RememberedFailure           = "RememberedFailure"
	WorkersAtCopyBound          = "WorkersAtCopyBound"
	NoWorkerOfThisOutputVersion = "NoWorkerOfThisOutputVersion"
	NoTranscodeStore            = "NoTranscodeStore"
	NoProbedDuration            = "NoProbedDuration"
)

// Reasons is the whole vocabulary of the decision line, its counters and TranscodeReasons: Jellyfin's names where it has
// one, and jellyscale's own. docs/running.md lists each.
func Reasons() []string {
	return []string{
		"ContainerNotSupported", "VideoCodecNotSupported", "AudioCodecNotSupported", "SubtitleCodecNotSupported",
		"SecondaryAudioNotSupported", "VideoProfileNotSupported", "VideoLevelNotSupported", "VideoResolutionNotSupported",
		"InterlacedVideoNotSupported", "AudioChannelsNotSupported", "ContainerBitrateExceedsLimit", "VideoRangeTypeNotSupported",
		NoWorkerRunning, NoWorkerWithFreeCores, NoWorkerHoldsIt, NoWorkerWithFreeMemory, NoWorkerWithFreeScratch, NoWorkerHasTheMemory, NoWorkerHasTheScratch, JobNotPriced, StoreCannotKeepUp, TranscodeStoreMismatch, RememberedFailure,
		WorkersAtCopyBound, NoWorkerOfThisOutputVersion, NoTranscodeStore, NoProbedDuration,
	}
}
