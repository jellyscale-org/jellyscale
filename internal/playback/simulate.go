package playback

import (
	"context"
	"errors"
	"log/slog"

	"jellyscale/internal/collection"
)

type dryRunKey struct{}

func isDryRun(ctx context.Context) bool {
	dry, _ := ctx.Value(dryRunKey{}).(bool)
	return dry
}

// Simulate is Play's decision for a request, with nothing recorded, reserved or
// made, so the capacity it reports is a look at this moment. The account's limit
// of live playbacks, which only a viewer has, is not looked at.
func (service *Service) Simulate(ctx context.Context, request Request) (Explanation, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	ctx = explaining(context.WithValue(ctx, dryRunKey{}, true))
	request = request.limited(service.MaxPicture)
	request.dry = true
	// With no viewer there is no place to resume from.
	if request.StartMs == nil {
		request.StartMs = new(int64)
	}
	copies, checking, err := collection.Copies(ctx, service.Pool, request.TitleID)
	if err != nil {
		return Explanation{}, err
	}
	all, err := service.candidates(ctx, Who{}, request, copies, checking)
	if err != nil {
		return Explanation{}, err
	}
	// A spent budget: capacity is looked at once, never waited for.
	who := Who{}
	sent, started, _, err := service.chooseAndStart(ctx, &who, request, &all, &joinBudget{})
	if err != nil {
		err = service.restated(ctx, who, request, copies, checking, err)
	}
	var refused Refusal
	switch {
	case errors.As(err, &refused):
		return explanationOf(ctx, request, all, nil, Started{}, refused), nil
	case err != nil:
		return Explanation{}, err
	}
	return explanationOf(ctx, request, all, &sent, started, ""), nil
}

type previewKey struct{}

func isPreview(ctx context.Context) bool {
	preview, _ := ctx.Value(previewKey{}).(bool)
	return preview
}

// Preview is the choice Start would make for the same request on an idle server:
// nothing is recorded, reserved or made, and no load is looked at, neither what
// the workers run nor the account's running playbacks.
func (service *Service) Preview(ctx context.Context, who Who, request Request) (Started, error) {
	request.dry = true
	ctx = context.WithValue(context.WithValue(ctx, dryRunKey{}, true), previewKey{}, true)
	return service.Start(ctx, who, request)
}

// operatorLog is where a choice tells the operator of a play: a preview is none,
// so it tells nowhere.
func operatorLog(ctx context.Context) *slog.Logger {
	if isPreview(ctx) {
		return slog.New(slog.DiscardHandler)
	}
	return slog.Default()
}
