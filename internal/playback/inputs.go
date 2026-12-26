package playback

import (
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// admissionInputs is what Play counted when it refused a conversion as
// machines-too-slow, kept in that failure's record: the workers and the cores
// each held, the cost of the spec asked for and a summary of it. The operator
// reads it to tell a machine that is too slow from a worker that was not
// counted. It names no film, file, place, viewer or device: the spec's fields
// are chosen one by one in specSummary, never the spec itself.
type admissionInputs struct {
	Cost    float64       `json:"cost"`
	Workers []workerCores `json:"workers"`
	// SlowPair says the refusal is the spec's record of a pair of workers that fell
	// behind real time, not the cores counted, which may hold the job.
	SlowPair bool        `json:"slowPair,omitempty"`
	Spec     specSummary `json:"spec"`
}

// workerCores is one worker counted: the cores it holds now, and the cores it
// started with before it learned its own, in reference cores.
type workerCores struct {
	Cores       float64 `json:"cores"`
	StartedWith float64 `json:"startedWith"`
}

// specSummary is what the spec asks of a machine: the fields that price it and
// make it differ from the viewer's other choices, and the spec's hash to find its
// jobs by.
type specSummary struct {
	Hash                string `json:"hash"`
	AudioIndex          int    `json:"audioIndex"`
	SubtitleBurnt       bool   `json:"subtitleBurnt,omitempty"`
	Copy                bool   `json:"copy,omitempty"`
	Recode              string `json:"recode,omitempty"`
	VideoCodec          string `json:"videoCodec,omitempty"`
	Prepared            bool   `json:"prepared,omitempty"`
	Width               int    `json:"width"`
	Height              int    `json:"height"`
	SourceCodec         string `json:"sourceCodec,omitempty"`
	SourceHeight        int    `json:"sourceHeight,omitempty"`
	ToneMap             string `json:"toneMap,omitempty"`
	HDR                 string `json:"hdr,omitempty"`
	AudioEncode         string `json:"audioEncode,omitempty"`
	AudioEncodeChannels int    `json:"audioEncodeChannels,omitempty"`
	GPUDecode           string `json:"gpuDecode,omitempty"`
}

// trackInputs records the resolved track(s) refused with track-unavailable, or
// which track kind(s) failed to match for track-not-found. Raw client-supplied
// track IDs are never stored here.
type trackInputs struct {
	AudioTrackID    string `json:"audioTrackId,omitempty"`
	SubtitleTrackID string `json:"subtitleTrackId,omitempty"`
	AudioMissing    bool   `json:"audioMissing,omitempty"`
	SubtitleMissing bool   `json:"subtitleMissing,omitempty"`
}

// inputsOf is what a refusal keeps of the admission that made it: the counted
// workers, cost and spec of a machines-too-slow refusal, whose words alone do not
// tell a real limit from a fault in the counting, and nothing of any other.
func inputsOf(refusal Refusal, admission transcode.Admission, made spec.Spec) *admissionInputs {
	if refusal != MachinesTooSlow {
		return nil
	}
	inputs := &admissionInputs{
		Cost: admission.Cost, Workers: make([]workerCores, 0, len(admission.Machines)), SlowPair: admission.SlowPair,
		Spec: specSummary{
			Hash: made.Hash(), AudioIndex: made.AudioIndex, SubtitleBurnt: made.Subtitle != nil,
			Copy: made.Copy, Recode: made.Recode, VideoCodec: made.VideoCodec, Prepared: made.Prepared, Width: made.Width, Height: made.Height,
			SourceCodec: made.SourceCodec, SourceHeight: made.SourceHeight, ToneMap: made.ToneMap, HDR: made.HDR,
			AudioEncode: made.AudioEncode, AudioEncodeChannels: made.AudioEncodeChannels, GPUDecode: string(made.GPUDecode),
		},
	}
	for _, machine := range admission.Machines {
		inputs.Workers = append(inputs.Workers, workerCores{Cores: machine.Held, StartedWith: machine.Start})
	}
	return inputs
}
