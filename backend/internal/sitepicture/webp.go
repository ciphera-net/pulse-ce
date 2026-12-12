package sitepicture

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// The picture's bytes reach browsers on pulse-api.ciphera.net, so they are never served as the runner wrote them: a
// Chrome that a page took over could write any file there (an internal note, M3).
// Only one shape is accepted, the one Chrome's screenshot writes, and it is served in WebP's simplest form.
//
// Measured 05-12-2026 on every picture of twelve sites: Chrome writes "RIFF", "WEBP", a VP8X header (flags 0x20: an
// ICC profile and nothing else; the canvas 1280 by 800), an ICCP chunk (456 bytes) and one lossy key frame ("VP8 ",
// 1280 by 800). simpleWebP checks exactly that and answers the frame alone: "RIFF", "WEBP", the one "VP8 " chunk, its
// bytes unchanged. So a browser runs only WebP's lossy decoder on what we serve: no lossless (VP8L, the decoder of
// CVE-2023-4863), no alpha, no animation, no metadata, no colour profile to parse.

// The window the runner draws (runner/picture-page.mjs, PICTURE_VIEWPORT).
const (
	pictureWidth  = 1280
	pictureHeight = 800
	// iccMax bounds the profile Chrome writes (456 bytes) with room for another Chrome's.
	iccMax = 4096
	// vp8xICC is the VP8X flag for "an ICC profile follows"; every other flag (alpha, animation, EXIF, XMP) refuses.
	vp8xICC = 0x20
)

var errNotTheShape = errors.New("sitepicture: not the shape of a screenshot")

type webpChunk struct {
	fourCC string
	data   []byte
}

// riffChunks reads a RIFF WEBP file into its chunks, and fails unless the sizes agree exactly: the RIFF size is the
// file's length less 8, every chunk fits, odd chunks carry their pad byte, and nothing follows the last chunk.
func riffChunks(b []byte) ([]webpChunk, error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return nil, errNotTheShape
	}
	if int(binary.LittleEndian.Uint32(b[4:8])) != len(b)-8 {
		return nil, errNotTheShape
	}
	var chunks []webpChunk
	for pos := 12; pos < len(b); {
		if len(b)-pos < 8 {
			return nil, errNotTheShape
		}
		n := int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		end := pos + 8 + n
		if n < 0 || end > len(b) || end < pos {
			return nil, errNotTheShape
		}
		chunks = append(chunks, webpChunk{fourCC: string(b[pos : pos+4]), data: b[pos+8 : end]})
		pos = end + n&1
		if pos > len(b) {
			return nil, errNotTheShape
		}
	}
	return chunks, nil
}

// lossyKeyFrame checks a "VP8 " chunk's frame header: a key frame of the expected size, shown, version 0 to 3, its
// first partition inside the chunk, the start code VP8 requires, and no upscaling.
func lossyKeyFrame(f []byte) bool {
	if len(f) < 10 {
		return false
	}
	tag := uint32(f[0]) | uint32(f[1])<<8 | uint32(f[2])<<16
	keyFrame := tag&1 == 0
	version := (tag >> 1) & 7
	shown := (tag>>4)&1 == 1
	firstPartition := int(tag >> 5)
	if !keyFrame || version > 3 || !shown || firstPartition <= 0 || firstPartition > len(f)-10 {
		return false
	}
	if f[3] != 0x9d || f[4] != 0x01 || f[5] != 0x2a {
		return false
	}
	w := binary.LittleEndian.Uint16(f[6:8])
	h := binary.LittleEndian.Uint16(f[8:10])
	// The two top bits of each are the upscaling, which a screenshot never asks for.
	return w == pictureWidth && h == pictureHeight
}

// simpleWebP answers the picture in WebP's simple form when b is the shape above (Chrome's screenshot, or that same
// frame already in the simple form), and an error for anything else.
func simpleWebP(b []byte) ([]byte, error) {
	chunks, err := riffChunks(b)
	if err != nil {
		return nil, err
	}
	var frame []byte
	switch {
	case len(chunks) == 1 && chunks[0].fourCC == "VP8 ":
		frame = chunks[0].data
	case len(chunks) == 2 && chunks[0].fourCC == "VP8X" && chunks[1].fourCC == "VP8 " && extendedHeader(chunks[0].data, false):
		frame = chunks[1].data
	case len(chunks) == 3 && chunks[0].fourCC == "VP8X" && chunks[1].fourCC == "ICCP" && chunks[2].fourCC == "VP8 " &&
		extendedHeader(chunks[0].data, true) && len(chunks[1].data) <= iccMax:
		frame = chunks[2].data
	default:
		return nil, errNotTheShape
	}
	if !lossyKeyFrame(frame) {
		return nil, errNotTheShape
	}
	pad := len(frame) & 1
	out := make([]byte, 0, 20+len(frame)+pad)
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(4+8+len(frame)+pad))
	out = append(out, "WEBPVP8 "...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(frame)))
	out = append(out, frame...)
	if pad == 1 {
		out = append(out, 0)
	}
	return out, nil
}

// extendedHeader checks a VP8X chunk: ten bytes, no flag but the ICC profile's (and that one only when a profile
// follows), and the canvas of the expected size.
func extendedHeader(d []byte, withICC bool) bool {
	if len(d) != 10 {
		return false
	}
	want := byte(0)
	if withICC {
		want = vp8xICC
	}
	if d[0] != want || d[1] != 0 || d[2] != 0 || d[3] != 0 {
		return false
	}
	w := 1 + (int(d[4]) | int(d[5])<<8 | int(d[6])<<16)
	h := 1 + (int(d[7]) | int(d[8])<<8 | int(d[9])<<16)
	return w == pictureWidth && h == pictureHeight
}

// isSimpleWebP reports whether b is a picture as this package serves it: WebP's simple form, one lossy key frame of
// the expected size, and nothing else.
func isSimpleWebP(b []byte) bool {
	out, err := simpleWebP(b)
	return err == nil && bytes.Equal(out, b)
}
