package playback

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// Unconverted answers the sizes and ranges in which a title's picture reaches
// the device unconverted, by Play's own judging and ranking of its versions.
// Nothing is recorded or reserved. None of them ranks above what Play would
// send, and there are none where Play would convert the picture or refuse the
// title. judged is false where that cannot be told: Play would refuse while a
// version is still being checked, or what it would send has no known size.
func (service *Service) Unconverted(ctx context.Context, who Who, request Request) (formats []finding.PictureFormat, judged bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	ctx = context.WithValue(ctx, dryRunKey{}, true)
	request.dry, request.StartMs = true, new(int64)
	all, err := service.judged(ctx, who, request, collection.JudgingCopies)
	if err != nil {
		return nil, false, err
	}
	order := bestPictureFirst(request.Device, all)
	if len(order) == 0 {
		// Play refuses, though a version still being checked may yet be sent.
		return nil, !slices.ContainsFunc(all, func(each candidate) bool { return each.refusal == NotReady }), nil
	}
	sent := all[order[0]]
	var kept []finding.PictureFormat
	var untouched *candidate // the highest ranked of those kept
	for _, index := range order {
		if each := all[index]; deliveredBy(request.Device, each).kept {
			untouched = cmp.Or(untouched, &each)
			kept = append(kept, formatOf(request.Device, each))
		}
	}
	// Only where a re-encode ranks above an untouched picture can a busy or small
	// server change which one Play sends, so only there is capacity looked at.
	if !deliveredBy(request.Device, sent).kept && untouched != nil {
		// Play's own path, which plans from the keyframe index.
		if all, err = service.judged(ctx, who, request, collection.Copies); err != nil {
			return nil, false, err
		}
		sent, _, _, err = service.chooseAndStart(ctx, &who, request, &all, &joinBudget{})
		var refused Refusal
		if errors.As(err, &refused) {
			// Nothing can start now. A copied picture keeps its mark while no
			// worker is free.
			sent, err = *untouched, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	if !deliveredBy(request.Device, sent).kept {
		return nil, true, nil
	}
	best := formatOf(request.Device, sent)
	if best.Size == "" {
		return nil, false, nil
	}
	formats = slices.DeleteFunc(kept, func(format finding.PictureFormat) bool { return format.Size == "" || format.Compare(best) < 0 })
	slices.SortFunc(formats, finding.PictureFormat.Compare)
	return slices.Compact(formats), true, nil
}

func (service *Service) judged(ctx context.Context, who Who, request Request,
	load func(context.Context, *pgxpool.Pool, string) ([]collection.Copy, []string, error)) ([]candidate, error) {
	copies, checking, err := load(ctx, service.Pool, request.TitleID)
	if err != nil {
		return nil, err
	}
	return service.candidates(ctx, who, request, copies, checking)
}

func formatOf(device Device, each candidate) finding.PictureFormat {
	return finding.PictureFormat{Size: each.copy.Reading.Picture.SizeClass(), HDR: pictureSent(device, each).Shown}
}
