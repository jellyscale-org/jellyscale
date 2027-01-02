package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// chosenPictureColumns reads, of the items row i, the poster and the wide
// picture chosen for the title: the one waiting in next_pictures where there is
// one. A scan compares its choice with these.
const chosenPictureColumns = `COALESCE(i.next_pictures#>>'{poster,location}', i.picture_location, '') AS poster_location,
	COALESCE(i.next_pictures#>>'{poster,key}', i.picture_key, '') AS poster_key,
	COALESCE(i.next_pictures#>>'{poster,version}', i.picture_version, '') AS poster_version,
	COALESCE(i.next_pictures#>>'{wide,location}', i.wide_location, '') AS wide_location,
	COALESCE(i.next_pictures#>>'{wide,key}', i.wide_key, '') AS wide_key,
	COALESCE(i.next_pictures#>>'{wide,version}', i.wide_version, '') AS wide_version,
	COALESCE((i.next_pictures#>>'{wide,width}')::int, i.wide_width, 0) AS wide_width,
	COALESCE((i.next_pictures#>>'{wide,height}')::int, i.wide_height, 0) AS wide_height,
	COALESCE((i.next_pictures#>>'{wide,lettering}')::boolean, i.wide_lettering, false) AS wide_lettering`

// shownPictures is what the title's row takes of the pictures chosen for it,
// and what goes to next_pictures. A picture that is kept stays until the one
// chosen in its place is kept too: an app keeps what it is sent for a picture's
// address, so the address must not change before the new picture can be sent.
func shownPictures(ctx context.Context, tx pgx.Tx, changed *title) (poster PictureFile, wide WidePicture, next any, err error) {
	poster = PictureFile{Location: changed.PictureLocation, Key: changed.PictureKey, Version: changed.PictureVersion}
	wide = changed.Wide
	if changed.stored == nil {
		return poster, wide, nil, nil
	}
	var was WidePicture
	var wasPoster PictureFile
	if err := tx.QueryRow(ctx, `SELECT COALESCE(picture_location, ''), COALESCE(picture_key, ''), COALESCE(picture_version, ''),
			COALESCE(wide_location, ''), COALESCE(wide_key, ''), COALESCE(wide_version, ''),
			COALESCE(wide_width, 0), COALESCE(wide_height, 0), COALESCE(wide_lettering, false)
		FROM items WHERE id = $1::uuid FOR UPDATE`, changed.ID).Scan(&wasPoster.Location, &wasPoster.Key, &wasPoster.Version,
		&was.Location, &was.Key, &was.Version, &was.Width, &was.Height, &was.Lettering); err != nil {
		return poster, wide, nil, err
	}
	waiting := map[string]any{}
	held, err := waitsFor(ctx, tx, wasPoster, poster)
	if err != nil {
		return poster, wide, nil, err
	}
	if held {
		waiting["poster"] = map[string]any{"location": poster.Location, "key": poster.Key, "version": poster.Version}
		poster = wasPoster
	}
	held, err = waitsFor(ctx, tx, was.PictureFile, wide.PictureFile)
	if err != nil {
		return poster, wide, nil, err
	}
	if held {
		waiting["wide"] = map[string]any{"location": wide.Location, "key": wide.Key, "version": wide.Version,
			"width": wide.Width, "height": wide.Height, "lettering": wide.Lettering}
		wide = was
	}
	if len(waiting) > 0 {
		next = waiting
	}
	return poster, wide, next, nil
}

// waitsFor says whether chosen has to wait before it takes was's place: was is
// kept and chosen is not yet. A picture no longer chosen at all goes at once.
func waitsFor(ctx context.Context, tx pgx.Tx, was, chosen PictureFile) (bool, error) {
	if was.Key == "" || chosen.Key == "" || was == chosen {
		return false, nil
	}
	var waits bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM subtitle_jobs WHERE key = $1 AND kind = 'pictures' AND state = 'done')
		AND NOT EXISTS (SELECT 1 FROM subtitle_jobs WHERE key = $2 AND kind = 'pictures' AND state = 'done')`,
		was.CopyFolder(), chosen.CopyFolder()).Scan(&waits)
	return waits, err
}
