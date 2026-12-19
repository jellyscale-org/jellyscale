package transcode

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// noViewer is the id a viewer row keeps once the person it named is purged.
const noViewer = "00000000-0000-0000-0000-000000000000"

// ForgetPersonIn makes the viewer rows of a purged person name no one, and
// stops them, inside the purge's own transaction. A row that names no one can no
// longer be stopped by its person, and one not stopped keeps its spec's work
// alive while it has asked recently. The rows stay: the sweep that ages out a
// spec's segments finds the spec by its viewers, so deleting them would leave the
// segments of a spec only that person watched with nothing to age them.
func ForgetPersonIn(ctx context.Context, tx pgx.Tx, profileID string) error {
	_, err := tx.Exec(ctx, `UPDATE transcode_viewers SET user_id = $2::uuid, stopped = true WHERE user_id = $1::uuid`, profileID, noViewer)
	return err
}
