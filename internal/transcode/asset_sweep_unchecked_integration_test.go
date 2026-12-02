//go:build integration

package transcode

import "testing"

func newVersionedAssetFilm(test *testing.T, storeTarget target) (*assetEnv, assetFilm, version, version) {
	test.Helper()
	env := newAssetEnv(test, storeTarget.fresh(test))
	film := env.addFilm(env.lib, "film", "new", streams("fp"))
	previous := env.putVersion(film, "old", streams("fp"), fontSum("previous "+film.id))
	current := env.putVersion(film, "new", streams("fp"))
	env.current(film, current)
	return env, film, previous, current
}

func TestTheAssetSweepKeepsEveryAssetOfAnUncheckedCopy(test *testing.T) {
	for _, candidate := range targets(test) {
		test.Run(candidate.name, func(test *testing.T) {
			env, film, previous, current := newVersionedAssetFilm(test, candidate)
			env.exec("UPDATE media_sources SET checked_token = NULL WHERE id = $1", film.id)

			if err := env.sweep(); err != nil {
				test.Fatal(err)
			}
			env.expect(append(previous.all(), current.all()...), true, "every version of an unchecked copy")
		})
	}
}

func TestTheAssetSweepKeepsAssetsWhenACopyBecomesUncheckedBeforeDelete(test *testing.T) {
	for _, candidate := range targets(test) {
		test.Run(candidate.name, func(test *testing.T) {
			env, film, previous, current := newVersionedAssetFilm(test, candidate)
			race := &assetRace{t: test, e: env, f: film, v1: previous, v2: current}
			err := race.heldSweep("after its state read", func() {
				env.exec("UPDATE media_sources SET checked_token = NULL WHERE id = $1", film.id)
			})
			if err != nil {
				test.Fatal(err)
			}
			env.expect(append(previous.all(), current.all()...), true, "assets of a copy that became unchecked before the delete")
		})
	}
}

func TestTheAssetSweepRemovesUnneededAssetsAfterACopyIsCheckedAgain(test *testing.T) {
	for _, candidate := range targets(test) {
		test.Run(candidate.name, func(test *testing.T) {
			env, film, previous, current := newVersionedAssetFilm(test, candidate)
			env.exec("UPDATE media_sources SET checked_token = NULL WHERE id = $1", film.id)
			if err := env.sweep(); err != nil {
				test.Fatal(err)
			}
			env.expect(previous.all(), true, "the previous version while its copy is unchecked")

			env.exec("UPDATE media_sources SET checked_token = object_etag WHERE id = $1", film.id)
			if err := env.sweep(); err != nil {
				test.Fatal(err)
			}
			env.expect(previous.all(), false, "the previous version once its copy is checked again")
			env.expect(current.all(), true, "the checked copy's current version")
		})
	}
}

func TestTheAssetSweepKeepsEveryAssetOfACopyWhoseReadingFailed(test *testing.T) {
	for _, candidate := range targets(test) {
		test.Run(candidate.name, func(test *testing.T) {
			env, film, previous, current := newVersionedAssetFilm(test, candidate)
			env.exec(`UPDATE readings SET state = 'failed', tracks = NULL WHERE media_source_id = $1`, film.id)

			if err := env.sweep(); err != nil {
				test.Fatal(err)
			}
			env.expect(append(previous.all(), current.all()...), true, "every version of a copy whose reading failed")
		})
	}
}
