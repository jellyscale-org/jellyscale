//go:build integration

package library

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
	"unicode/utf16"
)

func parityWithEncoding(t *testing.T, body []byte, encoding string) []byte {
	t.Helper()
	names := []string{"Opening", "", "Ending ✨"}
	samples := make([][]byte, len(names))
	for index, name := range names {
		length := binary.BigEndian.AppendUint16(nil, 0)
		if encoding == "utf8" {
			binary.BigEndian.PutUint16(length, uint16(len(name)))
			samples[index] = append(length, []byte(name)...)
			continue
		}
		words := utf16.Encode([]rune(name))
		binary.BigEndian.PutUint16(length, uint16(len(words)))
		samples[index] = append(samples[index], length...)
		if encoding == "utf16be" {
			samples[index] = append(samples[index], 0xfe, 0xff)
		} else {
			samples[index] = append(samples[index], 0xff, 0xfe)
		}
		for _, word := range words {
			var encoded [2]byte
			if encoding == "utf16be" {
				binary.BigEndian.PutUint16(encoded[:], word)
			} else {
				binary.LittleEndian.PutUint16(encoded[:], word)
			}
			samples[index] = append(samples[index], encoded[:]...)
		}
	}
	return parityWriteSamples(t, body, samples)
}

func parityVideoChapterFirst(t *testing.T, body []byte) []byte {
	t.Helper()
	var moov parityBox
	for _, candidate := range parityBoxes(body, 0, len(body)) {
		if candidate.kind == "moov" {
			moov = candidate
		}
	}
	if moov.size == 0 || moov.start+moov.size != len(body) {
		t.Fatal("the fixture's moov is not last")
	}
	children := parityBoxes(body, moov.start+8, moov.start+moov.size)
	real := parityBox{}
	for _, child := range children {
		if child.kind != "trak" {
			continue
		}
		mdia := parityChild(body, child, "mdia")
		handler := parityChild(body, mdia, "hdlr")
		if handler.size != 0 && string(body[handler.start+16:handler.start+20]) == "vide" {
			if real.size != 0 {
				t.Fatal("the fixture has more than one picture track")
			}
			real = child
		}
	}
	header := parityChild(body, real, "tkhd")
	if real.size == 0 || header.size == 0 || body[header.start+8] != 0 {
		t.Fatal("the fixture has no version-zero picture track")
	}
	realID := binary.BigEndian.Uint32(body[header.start+20:])
	chapterID := realID + 1
	chapter := bytes.Clone(body[real.start : real.start+real.size])
	binary.BigEndian.PutUint32(chapter[header.start+20-real.start:], chapterID)
	reference := binary.BigEndian.AppendUint32(nil, 20)
	reference = append(reference, "tref"...)
	reference = binary.BigEndian.AppendUint32(reference, 12)
	reference = append(reference, "chap"...)
	reference = binary.BigEndian.AppendUint32(reference, chapterID)
	linked := bytes.Clone(body[real.start : real.start+real.size])
	linked = append(linked, reference...)
	binary.BigEndian.PutUint32(linked, uint32(len(linked)))
	parts := make([][]byte, 0, len(children)+1)
	for _, child := range children {
		if child.start == real.start {
			parts = append(parts, chapter, linked)
			continue
		}
		parts = append(parts, body[child.start:child.start+child.size])
	}
	joined := slices.Concat(parts...)
	patched := slices.Concat(body[:moov.start+8], joined)
	binary.BigEndian.PutUint32(patched[moov.start:], uint32(8+len(joined)))
	return patched
}

type parityBox struct {
	start, size int
	kind        string
}

func parityBoxes(body []byte, start, end int) []parityBox {
	boxes := []parityBox{}
	for at := start; at+8 <= end; {
		size := int(binary.BigEndian.Uint32(body[at:]))
		header := 8
		if size == 1 {
			size = int(binary.BigEndian.Uint64(body[at+8:]))
			header = 16
		}
		if size == 0 {
			size = end - at
		}
		if size < header || at+size > end {
			break
		}
		boxes = append(boxes, parityBox{start: at, size: size, kind: string(body[at+4 : at+8])})
		at += size
	}
	return boxes
}

func parityChild(body []byte, parent parityBox, kind string) parityBox {
	for _, child := range parityBoxes(body, parent.start+8, parent.start+parent.size) {
		if child.kind == kind {
			return child
		}
	}
	return parityBox{}
}

type parityText struct {
	samples []parityBox
	stsz    int
	chunk   int
	elst    int
	mdhd    int
}

func parityTextLayout(t *testing.T, body []byte) parityText {
	t.Helper()
	var moov parityBox
	for _, candidate := range parityBoxes(body, 0, len(body)) {
		if candidate.kind == "moov" {
			moov = candidate
		}
	}
	if moov.size == 0 {
		t.Fatal("the fixture has no moov")
	}
	for _, trak := range parityBoxes(body, moov.start+8, moov.start+moov.size) {
		if trak.kind != "trak" {
			continue
		}
		mdia := parityChild(body, trak, "mdia")
		handler := parityChild(body, mdia, "hdlr")
		if handler.size == 0 || string(body[handler.start+16:handler.start+20]) != "text" {
			continue
		}
		minf := parityChild(body, mdia, "minf")
		table := parityChild(body, minf, "stbl")
		sizes := parityChild(body, table, "stsz")
		offsets := parityChild(body, table, "stco")
		edts := parityChild(body, trak, "edts")
		elst := parityChild(body, edts, "elst")
		if sizes.size == 0 || offsets.size == 0 || binary.BigEndian.Uint32(body[offsets.start+12:]) != 1 {
			t.Fatal("the chapter text is not in one listed chunk")
		}
		count := int(binary.BigEndian.Uint32(body[sizes.start+16:]))
		chunk := int(binary.BigEndian.Uint32(body[offsets.start+16:]))
		layout := parityText{stsz: sizes.start, chunk: chunk, elst: elst.start, mdhd: parityChild(body, mdia, "mdhd").start}
		at := chunk
		for index := range count {
			size := int(binary.BigEndian.Uint32(body[sizes.start+20+4*index:]))
			layout.samples = append(layout.samples, parityBox{start: at, size: size})
			at += size
		}
		return layout
	}
	t.Fatal("the fixture has no chapter text track")
	return parityText{}
}

func parityWriteSamples(t *testing.T, body []byte, samples [][]byte) []byte {
	t.Helper()
	layout := parityTextLayout(t, body)
	capacity := 0
	for _, sample := range layout.samples {
		capacity += sample.size
	}
	total := 0
	for _, sample := range samples {
		total += len(sample)
	}
	if total > capacity || len(samples) != len(layout.samples) {
		t.Fatalf("the samples need %d bytes in %d places; the fixture has %d", total, len(samples), capacity)
	}
	patched := bytes.Clone(body)
	at := layout.chunk
	for index, sample := range samples {
		copy(patched[at:], sample)
		binary.BigEndian.PutUint32(patched[layout.stsz+20+4*index:], uint32(len(sample)))
		at += len(sample)
	}
	return patched
}
