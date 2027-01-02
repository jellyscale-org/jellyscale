package playback

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// Reach is what Unconverted answers about one title: the sizes and ranges in
// which its picture reaches the device unconverted. Judged is false where that
// cannot be told.
type Reach struct {
	Formats []finding.PictureFormat
	Judged  bool
}

// asListedKey is set while a title of a list is judged as far as takes no read
// of its own. Its value names the copies converting failed for, by id and token:
// they are read once for the list, each version's keyframe index comes with its
// copy, and no re-encode is weighed.
type asListedKey struct{}

// Unconverted answers each request's Reach, in order, by Play's own judging and
// ranking of the title's versions. Nothing is recorded or reserved. None of a
// title's formats ranks above what Play would send, and there are none where
// Play would convert the picture or refuse the title. A title is not judged
// where Play would refuse while a version is still being checked, or what it
// would send has no known size. limited says the profile may be sent only the
// versions approved for it.
func (service *Service) Unconverted(ctx context.Context, who Who, requests []Request, limited bool) ([]Reach, error) {
	listCtx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	titleIDs := make([]string, len(requests))
	for at, request := range requests {
		titleIDs[at] = request.TitleID
	}
	copies, err := collection.CopiesOf(listCtx, service.Pool, titleIDs)
	if err != nil {
		return nil, err
	}
	var copyIDs []string
	for _, title := range copies {
		for _, each := range title.Copies {
			copyIDs = append(copyIDs, each.ID)
		}
	}
	failed, err := readReadinessCopyFaults(listCtx, service.Pool, copyIDs)
	if err != nil {
		return nil, err
	}
	kept, err := service.keptFor(listCtx, who, titleIDs...)
	if err != nil {
		return nil, err
	}
	reaches := make([]Reach, len(requests))
	for at, request := range requests {
		reaches[at], err = service.unconverted(ctx, who, request.asking(who, kept[request.TitleID]), copies[request.TitleID], failed, limited)
		if err != nil {
			return nil, err
		}
	}
	return reaches, nil
}

func (service *Service) unconverted(ctx context.Context, who Who, request Request, title collection.TitleCopies, failed map[string]string, limited bool) (Reach, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	ctx = context.WithValue(ctx, dryRunKey{}, true)
	request.dry, request.StartMs = true, new(int64)
	request = request.limited(service.MaxPicture)
	copies, checking := title.Copies, title.Checking
	if limited {
		// A copy still being checked is in no approval's reach, so this
		// profile is not waiting on one.
		checking = nil
	}
	// A kept track may take a re-encode of the picture, so a title with one is
	// judged as Play judges it, at the cost of reads of its own.
	// shortcut: such a title reads for itself; share those reads if lists of them
	// grow slow.
	listed := ctx
	if kept := request.kept; kept == nil || kept.audio == nil && kept.subtitle == nil {
		listed = context.WithValue(ctx, asListedKey{}, failed)
	}
	all, err := service.candidates(listed, who, request, copies, checking)
	if err != nil {
		return Reach{}, err
	}
	// A re-encode changes the answer only beside a picture sent untouched or a
	// version still being checked, so only there are the versions judged again
	// with it.
	unplayed := func(each candidate) bool { return each.refusal == DeviceCannotPlay }
	weighed := func(each candidate) bool {
		return each.refusal == NotReady || each.refusal == "" && deliveredBy(request.Device, each).kept
	}
	if slices.ContainsFunc(all, unplayed) && slices.ContainsFunc(all, weighed) {
		if all, err = service.candidates(ctx, who, request, copies, checking); err != nil {
			return Reach{}, err
		}
	}
	if err := dropUnsentSound(ctx, request, all); err != nil {
		return Reach{}, err
	}
	order := bestPictureFirst(request.Device, all)
	if len(order) == 0 {
		// Play refuses, though a version still being checked may yet be sent.
		return Reach{Judged: !slices.ContainsFunc(all, func(each candidate) bool { return each.refusal == NotReady })}, nil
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
	// Only where a re-encode ranks above an untouched picture, or carries a kept
	// track Play may give up, can a busy or small server change which one Play
	// sends, so only there is capacity looked at.
	if !deliveredBy(request.Device, sent).kept && (untouched != nil || sent.picked != (keptPick{})) {
		sent, _, _, err = service.chooseAndStart(ctx, &who, request, &all, &joinBudget{})
		var refused Refusal
		if errors.As(err, &refused) {
			if untouched == nil {
				return Reach{Judged: true}, nil
			}
			// Nothing can start now. A copied picture keeps its mark while no
			// worker is free.
			sent, err = *untouched, nil
		}
		if err != nil {
			return Reach{}, err
		}
	}
	if !deliveredBy(request.Device, sent).kept {
		return Reach{Judged: true}, nil
	}
	best := formatOf(request.Device, sent)
	if best.Size == "" {
		return Reach{}, nil
	}
	formats := slices.DeleteFunc(append(kept, best), func(format finding.PictureFormat) bool { return format.Size == "" || format.Compare(best) < 0 })
	slices.SortFunc(formats, finding.PictureFormat.Compare)
	return Reach{Formats: slices.Compact(formats), Judged: true}, nil
}

func formatOf(device Device, each candidate) finding.PictureFormat {
	return finding.PictureFormat{Size: each.copy.Reading.Picture.SizeClass(), HDR: pictureSent(device, each).Shown}
}
