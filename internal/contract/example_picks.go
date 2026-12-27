package contract

import (
	"encoding/json"
	"fmt"
	"slices"
)

// checkPickExamples refuses an answer example that confirms a track pick without
// a way to play it: apps are built from the examples, and a confirmed pick always
// has its place in the file, is the stream's sound, or has a WebVTT or bitmap-cues link.
func checkPickExamples(document map[string]any, routes []route) error {
	paths, _ := document["paths"].(map[string]any)
	for _, item := range routes {
		if item.operation.OperationID == "getPlaybackDelivery" {
			continue
		}
		methods, _ := paths[item.path].(map[string]any)
		published, _ := methods[item.method].(map[string]any)
		responses, _ := published["responses"].(map[string]any)
		for status, raw := range responses {
			response, _ := raw.(map[string]any)
			content, _ := response["content"].(map[string]any)
			media, _ := content["application/json"].(map[string]any)
			examples, _ := media["examples"].(map[string]any)
			for name, raw := range examples {
				example, _ := raw.(map[string]any)
				if err := checkPicks(example["value"]); err != nil {
					return fmt.Errorf("operation %s, %s example %s: %w", item.operation.OperationID, status, name, err)
				}
			}
			if err := checkPicks(media["example"]); err != nil {
				return fmt.Errorf("operation %s, %s example: %w", item.operation.OperationID, status, err)
			}
		}
	}
	return nil
}

func checkPicks(value any) error {
	object, _ := value.(map[string]any)
	if object["selectedAudioTrackId"] == nil && object["selectedSubtitleTrackId"] == nil {
		return nil
	}
	data, err := json.Marshal(object)
	if err != nil {
		return err
	}
	var answer struct {
		Audio            []trackAsked `json:"audio"`
		Subtitles        []trackAsked `json:"subtitles"`
		SelectedAudio    string       `json:"selectedAudioTrackId"`
		SelectedSubtitle string       `json:"selectedSubtitleTrackId"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return err
	}
	if answer.SelectedAudio != "" && !slices.ContainsFunc(answer.Audio, playable(answer.SelectedAudio, "in-stream", "separate-stream")) {
		return fmt.Errorf("selectedAudioTrackId %s has no in-file entry with its fileOrder, nor an in-stream or separate-stream one", answer.SelectedAudio)
	}
	if answer.SelectedSubtitle != "" && !slices.ContainsFunc(answer.Subtitles, playable(answer.SelectedSubtitle, "webvtt", "bitmap-cues")) {
		return fmt.Errorf("selectedSubtitleTrackId %s has no in-file entry with its fileOrder, nor a webvtt or bitmap-cues one with its link", answer.SelectedSubtitle)
	}
	return nil
}

// playable is whether a track entry is the pick's and plays: in the file at its
// place, or delivered another way its kind has (a subtitle at its link).
func playable(id string, other ...string) func(trackAsked) bool {
	return func(track trackAsked) bool {
		if track.TrackID != id {
			return false
		}
		if track.Delivery == "in-file" {
			return track.FileOrder != nil
		}
		return slices.Contains(other, track.Delivery) && (track.Delivery == "in-stream" || track.Delivery == "separate-stream" || track.Link != "")
	}
}
