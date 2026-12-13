// The pilot's client and reference player live in the shared probeclient
// package (tools/internal/probeclient), which the conformance suite also
// uses. These aliases keep the pilot's own names; newClient is the one
// place the pilot's published refusal vocabulary is attached, so a reason
// reaches a gate only through results.go's list.
package main

import "jellyscale/tools/internal/probeclient"

type client = probeclient.Client
type player = probeclient.Player
type playJob = probeclient.PlayJob
type playOutcome = probeclient.PlayOutcome
type playback = probeclient.Playback
type filmEntry = probeclient.FilmEntry
type trackInfo = probeclient.TrackInfo
type titleVersion = probeclient.TitleVersion
type tailWriter = probeclient.TailWriter

var (
	loadToken         = probeclient.LoadToken
	storeToken        = probeclient.StoreToken
	plainRequestError = probeclient.PlainRequestError
	pickTracks        = probeclient.PickTracks
)

// linkSecret is a media link's secret in a path, as no log or error may
// carry it.
var linkSecret = probeclient.LinkSecret

func newClient(target string) *client {
	api := probeclient.NewClient(target)
	api.ReasonSanitizer = sanitizeRefusal
	return api
}

// pageHTML is the pilot's page: the shared stand-in player plus the
// recovery and sustain scripts its gates drive.
func pageHTML(ref *player) (string, error) {
	return ref.PageHTML(recoverPageScript, sustainPageScript)
}
