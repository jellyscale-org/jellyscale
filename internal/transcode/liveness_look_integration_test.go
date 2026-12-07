//go:build integration

package transcode

import "context"

// lookForTheDead is one look of a locked worker, and says whether it found this
// worker among the dead.
func (w *Worker) lookForTheDead(ctx context.Context) bool {
	look := &lookConn{w: w}
	defer look.close()
	ev := w.look(ctx, look)
	return ev == evRowGone || ev == evOwnLockMissing
}
