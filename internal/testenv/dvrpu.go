package testenv

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
)

// DVRPU describes a minimal synthetic Dolby Vision UNSPEC62 RPU NAL unit for
// integration tests verifying ffprobe parsing of Profile 7 enhancement layers.
type DVRPU struct {
	DisableResidual bool
	ELSpatial       bool
	// CoefDataType 0 is fixed-point (using CoefLog2Denom, default 14);
	// 1 is floating-point (normalized to denom 32 by ffmpeg).
	CoefDataType  int
	CoefLog2Denom int
	NLQOffset     uint32
	VDRInMaxInt   uint32
	SlopeFrac     uint32
	ThresholdFrac uint32
}

type bitWriter struct {
	bits []byte
}

func (w *bitWriter) u(val uint64, n int) {
	for i := n - 1; i >= 0; i-- {
		w.bits = append(w.bits, byte((val>>uint(i))&1))
	}
}

func (w *bitWriter) ue(val uint64) {
	code := val + 1
	n := 0
	for tmp := code; tmp > 0; tmp >>= 1 {
		n++
	}
	for range n - 1 {
		w.bits = append(w.bits, 0)
	}
	w.u(code, n)
}

func (w *bitWriter) se(val int64) {
	if val <= 0 {
		w.ue(uint64(-2 * val))
		return
	}
	w.ue(uint64(2*val - 1))
}

func (w *bitWriter) toBytes() []byte {
	for len(w.bits)%8 != 0 {
		w.bits = append(w.bits, 0)
	}
	out := make([]byte, len(w.bits)/8)
	for i := range out {
		var b byte
		for j := range 8 {
			b = (b << 1) | w.bits[i*8+j]
		}
		out[i] = b
	}
	return out
}

func crc32MPEG2(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func addHEVCEPB(data []byte) []byte {
	out := make([]byte, 0, len(data)+8)
	zeros := 0
	for _, b := range data {
		if zeros >= 2 && b <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func buildDVUNSPEC62(r DVRPU) []byte {
	denom := r.CoefLog2Denom
	if denom == 0 {
		denom = 14
	}
	vdrMaxInt := r.VDRInMaxInt
	if vdrMaxInt == 0 {
		vdrMaxInt = 1
	}
	var w bitWriter
	w.u(2, 6)   // rpu_type
	w.u(18, 11) // rpu_format (Profile 7/8)
	w.u(1, 4)   // vdr_rpu_profile = 1
	w.u(0, 4)   // vdr_rpu_level
	w.u(1, 1)   // vdr_seq_info_present_flag
	w.u(0, 1)   // chroma_resampling_explicit_filter_flag
	w.u(uint64(r.CoefDataType), 2)
	if r.CoefDataType == 0 {
		w.ue(uint64(denom))
	}
	w.u(1, 2) // vdr_rpu_normalized_idc
	w.u(0, 1) // bl_video_full_range_flag
	w.ue(2)   // bl_bit_depth_minus8 (10-bit)
	w.ue(2)   // el_bit_depth_minus8 (10-bit)
	w.ue(4)   // vdr_bit_depth_minus8 (12-bit)
	w.u(0, 1) // spatial_resampling_filter_flag
	w.u(0, 3) // reserved_zero_3bits
	if r.ELSpatial {
		w.u(1, 1)
	} else {
		w.u(0, 1)
	}
	if r.DisableResidual {
		w.u(1, 1)
	} else {
		w.u(0, 1)
	}
	w.u(1, 1) // vdr_dm_metadata_present_flag
	w.u(0, 1) // use_prev_vdr_rpu_flag
	w.ue(0)   // vdr_rpu_id
	w.ue(0)   // mapping_color_space
	w.ue(0)   // mapping_chroma_format_idc
	for range 3 {
		w.ue(0)
		w.u(0, 10)
		w.u(1023, 10)
	}
	if !r.DisableResidual {
		w.u(0, 3) // nlq_method_idc = linear_dz
		w.u(0, 10)
		w.u(1023, 10)
	}
	w.ue(0) // num_x_partitions_minus1
	w.ue(0) // num_y_partitions_minus1
	for range 3 {
		w.ue(0)   // mapping_idc = polynomial
		w.ue(0)   // poly_order_minus1 = 0 (order 1)
		w.u(0, 1) // linear_interp_flag
		if r.CoefDataType == 0 {
			w.se(0)
			w.u(0, denom)
			w.se(1)
			w.u(0, denom)
		} else {
			w.u(0, 32)
			w.u(uint64(math.Float32bits(1.0)), 32)
		}
	}
	if !r.DisableResidual {
		for range 3 {
			w.u(uint64(r.NLQOffset), 10)
			if r.CoefDataType == 0 {
				w.ue(uint64(vdrMaxInt))
				w.u(0, denom)
				w.ue(0)
				w.u(uint64(r.SlopeFrac), denom)
				w.ue(0)
				w.u(uint64(r.ThresholdFrac), denom)
			} else {
				w.u(uint64(math.Float32bits(float32(vdrMaxInt))), 32)
				slope := float32(0)
				if r.SlopeFrac > 0 {
					slope = 0.25
				}
				thresh := float32(0)
				if r.ThresholdFrac > 0 {
					thresh = 0.01
				}
				w.u(uint64(math.Float32bits(slope)), 32)
				w.u(uint64(math.Float32bits(thresh)), 32)
			}
		}
	}
	// Minimal DM metadata block (BT.2020 PQ defaults, no extension blocks).
	w.ue(0)
	w.ue(0)
	w.ue(0)
	for _, v := range []int16{9574, 0, 13802, 9574, -1540, -5348, 9574, 17610, 0} {
		w.u(uint64(uint16(v)), 16)
	}
	for _, v := range []uint32{16777216, 134217728, 134217728} {
		w.u(uint64(v), 32)
	}
	for _, v := range []int16{7222, 8771, 390, 2654, 12430, 1300, 0, 422, 15962} {
		w.u(uint64(uint16(v)), 16)
	}
	w.u(65535, 16)
	w.u(0, 16)
	w.u(0, 16)
	w.u(0, 32)
	w.u(10, 5)
	w.u(0, 2)
	w.u(0, 2)
	w.u(0, 2)
	w.u(7, 12)
	w.u(3079, 12)
	w.u(42, 10)
	w.ue(0)

	body := w.toBytes()
	payload := append([]byte{0x19}, body...)
	crc := binary.BigEndian.AppendUint32(nil, crc32MPEG2(body))
	full := append(append(payload, crc...), 0x80)
	return append([]byte{0x7c, 0x01}, addHEVCEPB(full)...)
}

// MakeDVProfile7Film writes a synthetic HEVC Main 10 PQ MP4 with a Profile 7
// dvcC box and optional embedded UNSPEC62 RPU NAL units.
func MakeDVProfile7Film(out string, rpu *DVRPU) error {
	dir := filepath.Dir(out)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	base := out + ".base.hevc"
	defer os.Remove(base)
	if err := runFixture("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:size=128x72:rate=24:duration=1",
		"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le",
		"-x265-params", "keyint=24:bframes=0:log-level=error:"+x265PQ,
		"-f", "hevc", base); err != nil {
		return err
	}
	input := base
	if rpu != nil {
		raw, err := os.ReadFile(base)
		if err != nil {
			return err
		}
		nalRPU := buildDVUNSPEC62(*rpu)
		var with bytes.Buffer
		for _, nal := range bytes.Split(raw, []byte{0, 0, 1}) {
			nal = bytes.TrimRight(nal, "\x00")
			if len(nal) < 3 {
				continue
			}
			with.Write([]byte{0, 0, 0, 1})
			with.Write(nal)
			if (nal[0]>>1)&0x3f < 32 {
				with.Write([]byte{0, 0, 0, 1})
				with.Write(nalRPU)
			}
		}
		input = out + ".rpu.hevc"
		defer os.Remove(input)
		if err := os.WriteFile(input, with.Bytes(), 0o644); err != nil {
			return err
		}
	}
	muxed := out + ".muxed.mp4"
	defer os.Remove(muxed)
	if err := runFixture("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-framerate", "24", "-i", input,
		"-c", "copy", "-tag:v", "hvc1", muxed); err != nil {
		return err
	}
	data, err := os.ReadFile(muxed)
	if err != nil {
		return err
	}
	data, err = AddDolbyVisionConfig(data, 7, 6, true)
	if err != nil {
		return err
	}
	return os.WriteFile(out, data, 0o644)
}
