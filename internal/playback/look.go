package playback

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/transcode"
)

// lookBound is the most a Play waits for all its looks at its files. Without an
// answer by then it goes on with what it would have chosen.
const lookBound = time.Second

// errFileGone says a copy about to be played has no file, and is now recorded
// so. It never leaves Start.
var errFileGone = errors.New("the copy's file is gone")

// playLooks are one Play's looks at its files.
type playLooks struct {
	left  time.Duration
	there map[string]bool // Copies looked at and not found gone.
	gone  bool            // Whether any was.
}

func (service *Service) newLooks() *playLooks {
	if service.Look == nil {
		return nil
	}
	return &playLooks{left: cmp.Or(service.LookBound, lookBound), there: map[string]bool{}}
}

// LookThroughStreams is the Look of a role with no films: it asks a running
// stream replica to look. The hub must be running to hear the answer.
func LookThroughStreams(pool *pgxpool.Pool, hub *collection.Hub) func(context.Context, string) bool {
	return func(ctx context.Context, copyID string) bool {
		replica, err := transcode.StreamReplica(ctx, pool)
		if err != nil {
			slog.Warn("a film's file could not be looked at before playing", "copy", copyID, "error", err)
		}
		return replica != "" && collection.AskLook(ctx, pool, hub, replica, copyID)
	}
}

// fileGone looks at the copy's file, once a Play and while the Play's bound
// lasts.
func (service *Service) fileGone(ctx context.Context, request Request, copyID string) bool {
	seen := request.looks
	if seen == nil || request.dry || seen.left <= 0 || seen.there[copyID] {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, seen.left)
	defer cancel()
	began := time.Now()
	gone := service.Look(bounded, copyID)
	seen.left -= time.Since(began)
	if gone {
		seen.gone = true
	} else {
		seen.there[copyID] = true
	}
	return gone
}

// lookAfterFailure records the file a failed conversion read, if it is gone,
// once the playback has left the copy: it ended, or moved to another one. A move
// reads from the copy what was playing, and a playback still on the file fails on
// it again; recorded now, the queued scan would change what that failure is told.
func (service *Service) lookAfterFailure(ctx context.Context, link Link) {
	if service.Look == nil || link.Plan.CopyID == "" {
		return
	}
	var stays bool
	err := service.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM playbacks
		WHERE id = $1::uuid AND ended_at IS NULL AND plan->>'copyId' = $2)`, link.PlaybackID, link.Plan.CopyID).Scan(&stays)
	if err != nil {
		slog.Warn("a failed conversion's film could not be looked at", "error", err)
	}
	if err != nil || stays {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, cmp.Or(service.LookBound, lookBound))
	defer cancel()
	service.Look(bounded, link.Plan.CopyID)
}

// refusedOverGoneFile looks at the rest of a refused title's files, so that one
// with none left is answered film-gone and not what kept a version from playing.
func (service *Service) refusedOverGoneFile(ctx context.Context, request Request, copies []collection.Copy, err error) bool {
	var refusal Refusal
	return errors.As(err, &refusal) && slices.ContainsFunc(copies, func(each collection.Copy) bool {
		return !each.Held && service.fileGone(ctx, request, each.ID)
	})
}

// withGone answers film-gone for the versions with no file: those recorded so,
// and, once this Play has found one, those a scan has since taken every copy of.
func withGone(request Request, all []candidate, copies []collection.Copy, checking, gone []string) []candidate {
	for index := range all {
		id := all[index].version.ID
		emptied := request.looks != nil && request.looks.gone &&
			!slices.ContainsFunc(copies, func(found collection.Copy) bool { return found.VersionID == id })
		if all[index].refusal == NotReady && !slices.Contains(checking, id) && (emptied || slices.Contains(gone, id)) {
			all[index].refusal = FilmGone
		}
	}
	// Picks choose among the versions that have them, so a gone one is added for
	// them only when the title has no other.
	if request.hasPicks() && request.VersionID == "" && len(all) > 0 {
		return all
	}
	for _, id := range gone {
		if !slices.ContainsFunc(all, func(each candidate) bool { return each.version.ID == id }) {
			all = append(all, candidate{version: collection.Version{ID: id}, refusal: FilmGone})
		}
	}
	return all
}
