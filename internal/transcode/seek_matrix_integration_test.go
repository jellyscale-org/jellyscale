//go:build integration

package transcode

import (
	"path/filepath"
	"testing"
)

// A DTS core track is never what stands in for DTS-HD MA: the probe tells them apart, and the kit
// refuses a film whose probe says otherwise (filmOf). This holds the kit's DTS films to it, on short films.
func TestTheProbeTellsDTSFromDTSHDMA(t *testing.T) {
	films := newSeekFilms(t)
	seen := map[string]string{}
	for _, a := range seekAudios() {
		if a.codec != "dts" {
			continue
		}
		media := films.filmOf(t, a, 20) // Fails unless the probe says the row's codec, profile and channels.
		_, profile, channels := probeAudio(t, filepath.Join(media, "film.mkv"))
		seen[a.name] = profile
		if a.vector == "" && profile == "DTS-HD MA" {
			t.Errorf("%s (a core track) probes as DTS-HD MA", a.name)
		}
		if a.vector != "" && (profile != "DTS-HD MA" || channels != a.channels) {
			t.Errorf("%s probes as %q with %d channels", a.name, profile, channels)
		}
	}
	if len(seen) != 5 {
		t.Errorf("the matrix has %d DTS films (%v), want the core in stereo and 5.1 and DTS-HD MA in 7.1 and 5.1 (twice)", len(seen), seen)
	}
}

// seekReach is how far past seekSegment the helper and failover checks may land: the reference holds that many segments and two more.
const seekReach = 40

// A seek past half of a film of more than 30 minutes that is re-encoded gets its segment, whatever the film's audio: answered,
// by one job that began at the segment and did not fail; with picture and sound from its first frame, which falls where a run from
// the film's start puts it. The matrix is each audio codec the dogfood's library holds, in stereo and 5.1 (DTS-HD MA in 7.1 and 5.1
// and, in 5.1, with a damaged head: see seekAudios), and each of the five that a client may take as it is also with the sound
// copied, each film of 30 minutes and 10 seconds. A row is one top-level test, so that test/shard.sh deals the rows to the shards.
//
// A run through a helper's chunk or after a failover begins mid-film as the seek's does, so its sound falls on the grid the
// codec's row proves; what those paths and a burnt image subtitle add is the codec's no matter. They run on two rows of their own
// (allPaths): AAC 5.1, and the damaged DTS-HD MA head the dogfood's film has. Each then gets the segment of the seek through a
// helper's chunk and through a failover, with and without the image subtitle burnt in.
func aSeekGetsItsSegment(t *testing.T, row string, allPaths bool) {
	films := newSeekFilms(t)
	a := seekRow(t, row)
	s := films.rig(t, films.film(t, a), a)
	for _, copied := range []bool{false, true} {
		if copied && !a.copyable {
			continue
		}
		for _, burn := range []bool{false, true} {
			if burn && !allPaths {
				continue
			}
			name := map[bool]string{false: "plain", true: "burnt"}[burn]
			if copied {
				name += "-copied"
			}
			t.Run(name, func(t *testing.T) {
				s.apply(a, copied, burn)
				throughOthers := allPaths && !copied
				end := seekSegment + 2
				if throughOthers {
					end = seekSegment + seekReach + 3
				}
				reference := s.fromTheStart(t, seekSegment-1, end, t.TempDir())
				t.Run("seek", func(t *testing.T) {
					checkSegment(t, s.seekTo(t, seekSegment), reference, seekSegment)
				})
				if !throughOthers {
					return
				}
				t.Run("through a helper's chunk", func(t *testing.T) { aSeekThroughAHelper(t, s, reference) })
				t.Run("through a failover", func(t *testing.T) { aSeekThroughAFailover(t, s, reference) })
			})
		}
	}
}

func TestASeekGetsItsSegment_aac_2(t *testing.T)     { aSeekGetsItsSegment(t, "aac-2", false) }
func TestASeekGetsItsSegment_aac_6(t *testing.T)     { aSeekGetsItsSegment(t, "aac-6", true) }
func TestASeekGetsItsSegment_ac3_2(t *testing.T)     { aSeekGetsItsSegment(t, "ac3-2", false) }
func TestASeekGetsItsSegment_ac3_6(t *testing.T)     { aSeekGetsItsSegment(t, "ac3-6", false) }
func TestASeekGetsItsSegment_eac3_2(t *testing.T)    { aSeekGetsItsSegment(t, "eac3-2", false) }
func TestASeekGetsItsSegment_eac3_6(t *testing.T)    { aSeekGetsItsSegment(t, "eac3-6", false) }
func TestASeekGetsItsSegment_dts_2(t *testing.T)     { aSeekGetsItsSegment(t, "dts-2", false) }
func TestASeekGetsItsSegment_dts_6(t *testing.T)     { aSeekGetsItsSegment(t, "dts-6", false) }
func TestASeekGetsItsSegment_dtshdma_8(t *testing.T) { aSeekGetsItsSegment(t, "dtshdma-8", false) }
func TestASeekGetsItsSegment_truehd_2(t *testing.T)  { aSeekGetsItsSegment(t, "truehd-2", false) }
func TestASeekGetsItsSegment_truehd_6(t *testing.T)  { aSeekGetsItsSegment(t, "truehd-6", false) }
func TestASeekGetsItsSegment_flac_2(t *testing.T)    { aSeekGetsItsSegment(t, "flac-2", false) }
func TestASeekGetsItsSegment_flac_6(t *testing.T)    { aSeekGetsItsSegment(t, "flac-6", false) }
func TestASeekGetsItsSegment_opus_2(t *testing.T)    { aSeekGetsItsSegment(t, "opus-2", false) }
func TestASeekGetsItsSegment_opus_6(t *testing.T)    { aSeekGetsItsSegment(t, "opus-6", false) }
func TestASeekGetsItsSegment_dtshdma_6(t *testing.T) { aSeekGetsItsSegment(t, "dtshdma-6", false) }
func TestASeekGetsItsSegment_dtshdma_6_head(t *testing.T) {
	aSeekGetsItsSegment(t, "dtshdma-6-head", true)
}
