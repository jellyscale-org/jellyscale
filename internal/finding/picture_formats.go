package finding

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/media"
	"jellyscale/internal/people"
	"jellyscale/internal/spec"
)

// PictureFormat is one size and range that a title's versions offer.
type PictureFormat struct {
	Size               string // 4k, 1080p, 720p or sd.
	HDR                string // As a version's picture names it.
	WithoutDolbyVision string // Set for Dolby Vision alone.
	// OverServerLimit says every version behind the pair is larger than the
	// server's largest picture.
	OverServerLimit bool
}

var (
	sizeOrder  = []string{"4k", "1080p", "720p", "sd"}
	rangeOrder = []string{"dolby-vision", "hdr10-plus", "hdr10", "hlg", "sdr"}
)

// Compare orders formats largest first, then richest range first.
func (f PictureFormat) Compare(other PictureFormat) int {
	return cmp.Or(
		cmp.Compare(slices.Index(sizeOrder, f.Size), slices.Index(sizeOrder, other.Size)),
		cmp.Compare(slices.Index(rangeOrder, f.HDR), slices.Index(rangeOrder, other.HDR)),
		cmp.Compare(f.WithoutDolbyVision, other.WithoutDolbyVision))
}

// pictureFormats reads, in one query for all of a list's films and episodes,
// the formats their versions offer. Only a version whose file is there and has
// been read says anything, and to a limited profile only one approved for it.
// A title with none, and any show, has no entry.
//
// A read version whose picture is not known (no size, no picture, stored facts
// that do not decode) adds no pair and may be of any range. So where every other
// pair is sdr the title says nothing, rather than read as standard range.
func pictureFormats(ctx context.Context, db rowQuerier, access people.AccessState, largest spec.Box, ids []string) (map[string][]PictureFormat, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	from, allowed := "checked_sources c", ""
	args := []any{ids}
	if access.Limited {
		args = append(args, access.ProfileID)
		// The episode predicate has a c of its own: name the title by t.id.
		from += " JOIN items t ON t.id = c.item_id LEFT JOIN items s ON s.id = t.parent_id"
		allowed = ` AND ((t.kind = 'film' AND ` + filmAllowedCopySQL("c", "t.id", "$2") +
			`) OR (t.kind = 'episode' AND ` +
			episodeAllowedCopySQL("c", "t.id", "s.id", "COALESCE(s.season, 0)", "s.parent_id", "$2") + `))`
	}
	rows, err := db.Query(ctx, `SELECT c.item_id::text, c.tracks FROM `+from+`
		WHERE c.item_id = ANY($1::uuid[]) AND c.state = 'present' AND c.reading_state = 'read'`+allowed, args...)
	if err != nil {
		return nil, err
	}
	formats, unknown := map[string][]PictureFormat{}, []string{}
	var id string
	var tracks []byte
	_, err = pgx.ForEachRow(rows, []any{&id, &tracks}, func() error {
		var reading media.Reading
		if err := json.Unmarshal(tracks, &reading); err != nil {
			slog.Warn("the stored facts of a listed title do not decode", "title", id, "error", err)
			unknown = append(unknown, id)
			return nil
		}
		if reading.Picture == nil || reading.Picture.SizeClass() == "" {
			unknown = append(unknown, id)
			return nil
		}
		formats[id] = append(formats[id], PictureFormat{Size: reading.Picture.SizeClass(),
			HDR: reading.Picture.HDR(), WithoutDolbyVision: reading.Picture.WithoutDolbyVision(),
			OverServerLimit: !largest.Holds(reading.Picture.Width, reading.Picture.Height)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range unknown {
		if !slices.ContainsFunc(formats[id], func(format PictureFormat) bool { return format.HDR != "sdr" }) {
			delete(formats, id)
		}
	}
	// Largest and richest first, each pair once however many files offer it.
	for id, each := range formats {
		slices.SortFunc(each, PictureFormat.Compare)
		// One version that fits is enough for its pair.
		for at := range each {
			each[at].OverServerLimit = !slices.ContainsFunc(each, func(other PictureFormat) bool {
				return !other.OverServerLimit && other.Compare(each[at]) == 0
			})
		}
		formats[id] = slices.Compact(each)
	}
	return formats, nil
}
