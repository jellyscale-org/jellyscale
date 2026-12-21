package library

import (
	"context"

	"jellyscale/internal/store"
)

// maxClusterHops is how many times a walk reads on in a cluster to find its
// Timestamp, when a CRC-32 and Voids stand before it that are longer than the
// bytes read there. A muxer writes one of each at most; more is no cluster to
// follow a read at a time.
const maxClusterHops = 4

// clusterSteps reads the Timestamp of a cluster from window, the bytes that begin
// at it, header of them its own header: the Timestamp in steps. A muxer may put a
// CRC-32 or a Void before it, and ffmpeg puts the CRC-32 there in every cluster.
// It is -1 if the first child that is neither is not a Timestamp that a time can
// be made of: an unsigned integer of up to 8 bytes, under 2^62 so that adding a
// block's time to it cannot wrap. When window ends before the Timestamp does,
// resume is where in the cluster to read on from, which for a Void is past its end.
func clusterSteps(window []byte, header int64) (steps, resume int64) {
	for header < int64(len(window)) {
		id, idHeader, size, ok := ebml(window[header:])
		if !ok {
			return -1, header // The window may end inside the header: a read from its start says.
		}
		end := header + idHeader + size
		switch {
		case size < 0:
			return -1, 0
		case id == mkvCRC32 || id == mkvVoid:
			header = end
		case id != mkvClusterTimestamp || size > 8:
			return -1, 0
		case end > int64(len(window)):
			return -1, header
		default:
			if steps := ebmlUint(window[header+idHeader : end]); steps < 1<<62 {
				return int64(steps), 0
			}
			return -1, 0
		}
	}
	return -1, header
}

// readClusterTimes finds the Timestamp of the clusters of packets that lead with
// more CRC-32 and Void than the bytes read of them held, by reading on from where
// the last of them ended, up to maxClusterHops times. What it does not find stays
// -1, which the walk's check refuses.
func readClusterTimes(ctx context.Context, s store.Store, object store.Object, packets []ImagePacket, budget *windowReadBudget) error {
	for range maxClusterHops {
		var want []store.ByteRange
		for i, packet := range packets {
			switch {
			case packet.clusterResume == 0:
			case packet.clusterResume >= object.Size:
				packets[i].clusterResume = 0 // The file ends inside what is skipped.
			default:
				want = append(want, store.ByteRange{From: packet.clusterResume, Length: min(walkHeaderLen, object.Size-packet.clusterResume)})
			}
		}
		if len(want) == 0 {
			return nil
		}
		reads, err := budget.read(ctx, s, object, want)
		if err != nil {
			return err
		}
		for i, packet := range packets {
			if packet.clusterResume == 0 {
				continue
			}
			steps, resume := clusterSteps(availableFromRanges(reads, packet.clusterResume), 0)
			packets[i].clusterSteps, packets[i].clusterResume = steps, 0
			if resume > 0 {
				packets[i].clusterResume = packet.clusterResume + resume
			}
		}
	}
	return nil
}
