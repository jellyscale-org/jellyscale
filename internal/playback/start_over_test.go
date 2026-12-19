package playback

import (
	"errors"
	"slices"
	"strconv"
	"testing"
)

// A Play that finds its device on another person starts over as that person, so
// the playback and the next version it tries are theirs, and settles when the
// device stays where it is.
func TestAPlayThatFindsItsDeviceMovedStartsOverAsThePersonItIsOn(t *testing.T) {
	who := Who{DeviceID: "device", ProfileID: "first"}
	var as []string
	moves := []string{"second", "third"}
	started, _, ok, err := startOver(&who, func(asked Who) (Started, string, bool, error) {
		as = append(as, asked.ProfileID)
		if len(moves) > 0 {
			next := moves[0]
			moves = moves[1:]
			return Started{}, "", false, personMoved{now: next}
		}
		return Started{ID: "playback"}, "hls", true, nil
	})
	if err != nil || !ok || started.ID != "playback" {
		t.Fatalf("the Play that settled on the third person: %+v, %v, %v, want it started", started, ok, err)
	}
	if want := []string{"first", "second", "third"}; !slices.Equal(as, want) {
		t.Errorf("the Play was written as %v, want %v", as, want)
	}
	if who.ProfileID != "third" || who.DeviceID != "device" {
		t.Errorf("the person is left as %+v, want the device's on the third person, whom the next version of the Play starts as", who)
	}
}

// A device that changes person faster than a Play can start would otherwise keep
// it, and what it holds meanwhile, from every other Play: after
// attemptsPerCandidate tries the Play is told to wait and ask again.
func TestAPlayThatKeepsFindingItsDeviceMovedAnswersWaitAgain(t *testing.T) {
	who := Who{ProfileID: "person 0"}
	tries := 0
	started, _, ok, err := startOver(&who, func(Who) (Started, string, bool, error) {
		tries++
		return Started{ID: "never"}, "hls", true, personMoved{now: "person " + strconv.Itoa(tries)}
	})
	if !errors.Is(err, WaitAgain) || ok || started.ID != "" {
		t.Errorf("the Play of a device that never settles: %+v, %v, %v, want %v", started, ok, err, WaitAgain)
	}
	if tries != attemptsPerCandidate {
		t.Errorf("the Play was written %d times, want %d", tries, attemptsPerCandidate)
	}
}

// What is not a move is answered as it is: a refusal, and a version that cannot
// start now, are no reason to write the playback again.
func TestAPlayThatIsRefusedOrNotStartedIsNotStartedOver(t *testing.T) {
	for name, refusal := range map[string]error{"refused": AccountStreamLimit, "not started": nil} {
		tries := 0
		who := Who{ProfileID: "first"}
		_, _, ok, err := startOver(&who, func(Who) (Started, string, bool, error) {
			tries++
			return Started{}, "", false, refusal
		})
		if err != refusal || ok || tries != 1 {
			t.Errorf("%s: the Play was written %d times and answered %v, %v, want once, as it was", name, tries, ok, err)
		}
	}
}
