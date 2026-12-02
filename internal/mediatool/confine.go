package mediatool

import "strings"

// FilmFormats are the containers of the video and sound files jellyscale reads.
// None takes another file or an address as its content, as a playlist, a list
// to join or a manifest does. The MP4 demuxer's external data references stay
// off, as ffmpeg has them unless asked.
const FilmFormats = "matroska,mov,avi,asf,mpeg,mpegts,ac3,eac3,dts,dtshd,truehd,aac,flac"

// SubtitleFormats are what a text subtitle file may turn out to be.
const SubtitleFormats = "srt,ass,webvtt,microdvd,mpl2,subviewer,subviewer1"

// ImageSubtitleFormats are what a copied picture subtitle file may be: PGS, or
// a VobSub index, whose .sub the demuxer reads as an MPEG stream.
const ImageSubtitleFormats = "sup,vobsub,mpeg"

// Confined are the options, given before the input they are for, that keep a
// tool to that input: only the protocols it needs and only the formats named.
// The input is what the server gave: a loopback address or a path of its own.
func Confined(input, formats string) []string {
	protocols := "file"
	if strings.HasPrefix(input, "http://127.0.0.1:") {
		protocols = "http,tcp"
	}
	return []string{"-protocol_whitelist", protocols, "-format_whitelist", formats}
}
