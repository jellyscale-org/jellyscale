//go:build integration

package playback

import (
	"context"
	"errors"
	"slices"
	"testing"

	"jellyscale/internal/spec"
)

// limitedService serves under the operator's largest picture size.
func limitedService(t *testing.T, service *Service, box spec.Box) *Service {
	t.Helper()
	service.MaxPicture = box
	return service
}

// fileOnly plays H.264 MP4 files up to 4K and takes no stream, so a film is
// never converted for it.
func fileOnly() Device {
	device := h2644KClient()
	device.Delivery = []string{"file"}
	return device
}

// Whatever a Play asks for, nothing larger than the server's limit is sent, and
// the answer names the limit that changed the choice.
func TestNoPlayPassesTheServersSizeLimit(t *testing.T) {
	original := originalRenditionID
	smaller := reencodedRenditionID("h264", "sdr", 1280, 720)
	for name, each := range map[string]struct {
		asked     spec.Box
		version   int // index of the version asked for, -1 for none
		rendition *string
		width     int
		why       []string
	}{
		"no limit of the app's":      {version: -1, width: 1920, why: []string{"server-picture-limit"}},
		"a higher limit":             {asked: uhd, version: -1, width: 1920, why: []string{"server-picture-limit"}},
		"a smaller limit":            {asked: hd, version: -1, width: 1280, why: []string{"picture-limit"}},
		"the larger version by hand": {version: 0, width: 1920, why: []string{"server-picture-limit"}},
		"the film's own picture":     {version: -1, rendition: &original, width: 1920},
		// The viewer chose the size: no limit changed it.
		"a smaller picture by hand": {version: 0, rendition: &smaller, width: 1280},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			seedWorker(t, pool)
			title, versions, ids := seedSizes(t, pool, uhd, fhd)
			request := Request{TitleID: title, Versions: versions, Device: h2644KClient(), MaxPicture: each.asked, RenditionID: each.rendition}
			if each.version >= 0 {
				request.VersionID = ids[each.version]
			}
			started, err := limitedService(t, explainService(pool), fhd).Start(context.Background(), seedViewer(t, pool), request)
			if err != nil {
				t.Fatal(err)
			}
			if picture := started.Picture; picture.Width != each.width || picture.Height > fhd.Height {
				t.Errorf("picture sent = %dx%d, want %d wide", picture.Width, picture.Height, each.width)
			}
			for _, limit := range []string{"picture-limit", "server-picture-limit"} {
				if slices.Contains(started.Why, limit) != slices.Contains(each.why, limit) {
					t.Errorf("why = %v, want the limits %v", started.Why, each.why)
				}
			}
		})
	}
}

// The server's limit is the reason only where nothing an app or a machine does
// would send the film: a cause that can clear keeps its own.
func TestARefusalForTheServersSizeLimit(t *testing.T) {
	original := originalRenditionID
	for name, each := range map[string]struct {
		sizes     []spec.Box
		device    Device
		asked     spec.Box
		version   int // index of the version asked for, -1 for none
		rendition *string
		busy      bool // a worker converts, with no core free
		refusal   Refusal
		action    string
	}{
		"only a larger file": {sizes: []spec.Box{uhd}, device: fileOnly(), version: -1,
			refusal: ServerPictureLimitNotMet, action: "ask-operator"},
		"only a larger file, under a smaller limit": {sizes: []spec.Box{uhd}, device: fileOnly(), asked: hd, version: -1,
			refusal: ServerPictureLimitNotMet, action: "ask-operator"},
		"only a larger file, picked by hand": {sizes: []spec.Box{uhd}, device: fileOnly(), version: 0, rendition: &original,
			refusal: ServerPictureLimitNotMet, action: "ask-operator"},
		"a larger picture picked beside one that fits": {sizes: []spec.Box{uhd, fhd}, device: fileOnly(), version: 0, rendition: &original,
			refusal: ServerPictureLimitNotMet, action: "choose-another"},
		"a larger version picked beside one that fits": {sizes: []spec.Box{uhd, fhd}, device: fileOnly(), version: 0,
			refusal: ServerPictureLimitNotMet, action: "choose-another"},
		"a larger picture picked that could be converted": {sizes: []spec.Box{uhd}, device: h2644KClient(), version: 0, rendition: &original,
			refusal: ServerPictureLimitNotMet, action: "choose-another"},
		"no machine converts yet": {sizes: []spec.Box{uhd}, device: h2644KClient(), version: -1,
			refusal: CannotConvertNow},
		"every machine is busy": {sizes: []spec.Box{uhd}, device: h2644KClient(), version: -1, busy: true,
			refusal: MachinesBusy},
		"the viewer's smaller limit": {sizes: []spec.Box{fhd}, device: fileOnly(), asked: hd, version: -1,
			refusal: PictureLimitNotMet},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			if each.busy {
				seedWorker(t, pool)
				holdCores(t, pool, 0.1)
			}
			title, versions, ids := seedSizes(t, pool, each.sizes...)
			request := Request{TitleID: title, Versions: versions, Device: each.device, MaxPicture: each.asked, RenditionID: each.rendition}
			if each.version >= 0 {
				request.VersionID = ids[each.version]
			}
			_, err := limitedService(t, explainService(pool), fhd).Start(context.Background(), seedViewer(t, pool), request)
			if !errors.Is(err, each.refusal) {
				t.Fatalf("Play: %v, want %s", err, each.refusal)
			}
			var limit LimitRefusal
			errors.As(err, &limit)
			if limit.Action != each.action {
				t.Errorf("action = %q, want %q", limit.Action, each.action)
			}
			if each.refusal == ServerPictureLimitNotMet && limit.PlaysWithout != nil {
				t.Errorf("playsWithout = %v, want none: no app can remove the server's limit", limit.PlaysWithout)
			}
		})
	}
}

// Before Play the server offers what Play would send, and refuses as Play does.
func TestPlayabilityKeepsTheServersSizeLimit(t *testing.T) {
	for name, each := range map[string]struct {
		sizes   []spec.Box
		refusal []Refusal // of each version, "" for one that plays
		action  string
	}{
		"nothing fits":            {[]spec.Box{uhd}, []Refusal{ServerPictureLimitNotMet}, "ask-operator"},
		"another version fits":    {[]spec.Box{uhd, fhd}, []Refusal{ServerPictureLimitNotMet, ""}, "choose-another"},
		"every version is larger": {[]spec.Box{uhd, uhd}, []Refusal{ServerPictureLimitNotMet, ServerPictureLimitNotMet}, "ask-operator"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			title, versions, ids := seedSizes(t, pool, each.sizes...)
			who := seedViewer(t, pool)
			here, err := limitedService(t, explainService(pool), fhd).PlayableHere(context.Background(), who.DeviceID, title, versions, fileOnly())
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				got := here[id]
				want, action := each.refusal[i], ""
				if want != "" {
					action = each.action
				}
				if got.Refusal != want || got.Action != action || got.Playable != (want == "") {
					t.Errorf("version %d: %+v, want refusal %q, action %q", i, got, want, action)
				}
			}
		})
	}
}

// A version that can't be read is no way to play the film within the limit; one
// still to be read, or read again, may be.
func TestOnlyAVersionThatMayBeReadCouldFit(t *testing.T) {
	original := originalRenditionID
	for name, each := range map[string]struct {
		state, reason string // of the 1080p version beside a 4K one
		again         bool   // the server reads it again on its own
		refusal       Refusal
		action        string // with the 4K version picked by hand
	}{
		"waiting to be read":     {state: "waiting", refusal: NotReady, action: "choose-another"},
		"failed, and read again": {state: "failed", reason: "read-failed", again: true, refusal: DeviceCannotPlay, action: "choose-another"},
		"failed for good":        {state: "failed", reason: "not-a-video", refusal: ServerPictureLimitNotMet, action: "ask-operator"},
		"unsupported":            {state: "unsupported", refusal: ServerPictureLimitNotMet, action: "ask-operator"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			title, _, ids := seedSizes(t, pool, uhd, fhd)
			if _, err := pool.Exec(context.Background(), `UPDATE readings SET state = $2, reason = NULLIF($3, ''),
				retry_at = CASE WHEN $4 THEN now() + interval '1 hour' END WHERE id = $1::uuid`,
				ids[1], each.state, each.reason, each.again); err != nil {
				t.Fatal(err)
			}
			service := limitedService(t, explainService(pool), fhd)
			viewer := seedViewer(t, pool)
			request := Request{TitleID: title, Versions: versionsOf(t, pool, title, 2), Device: fileOnly()}
			if _, err := service.Start(context.Background(), viewer, request); !errors.Is(err, each.refusal) {
				t.Errorf("Play: %v, want %s", err, each.refusal)
			}
			request.VersionID, request.RenditionID = ids[0], &original
			_, err := service.Start(context.Background(), viewer, request)
			var limit LimitRefusal
			if !errors.As(err, &limit) || limit.Refusal != ServerPictureLimitNotMet || limit.Action != each.action {
				t.Errorf("the 4K version by hand: %v with action %q, want %s with %q",
					err, limit.Action, ServerPictureLimitNotMet, each.action)
			}
		})
	}
}
