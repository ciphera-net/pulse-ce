package sitepicture

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

// The two real pictures. chromePic is Chrome's screenshot of a Pulse page as the picture runner wrote it: VP8X (the
// ICC flag, a canvas of 1280 by 800), ICCP (456 bytes) and one lossy key frame. simplePic is the same frame in WebP's
// simple form, written by a separate script (not by this package) and decoded by a second decoder to the same pixels
// (the design's Log, 05-12-2026): what this package keeps and serves.
var (
	chromePic = mustRead("testdata/chrome-first-screen.webp")
	simplePic = mustRead("testdata/simple-first-screen.webp")
)

func mustRead(name string) []byte {
	b, err := os.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return b
}

// vp8Frame is a lossy key frame as lossyKeyFrame reads it: the ten header bytes (a shown key frame of version 0, a
// first partition of one byte, the start code, 1280 by 800), then n bytes of fill. Nothing here decodes a frame, so
// the fill makes distinct pictures of any size.
func vp8Frame(n int, fill byte) []byte {
	tag := uint32(1)<<4 | uint32(1)<<5 // bit 0 clear: a key frame; version 0; bit 4: shown; first partition 1
	f := []byte{byte(tag), byte(tag >> 8), byte(tag >> 16), 0x9d, 0x01, 0x2a}
	f = binary.LittleEndian.AppendUint16(f, pictureWidth)
	f = binary.LittleEndian.AppendUint16(f, pictureHeight)
	return append(f, bytes.Repeat([]byte{fill}, n)...)
}

// riff is a RIFF WEBP file of chunks, every size right and every odd chunk padded.
func riff(chunks ...webpChunk) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c.fourCC...)
		body = binary.LittleEndian.AppendUint32(body, uint32(len(c.data)))
		body = append(body, c.data...)
		if len(c.data)%2 == 1 {
			body = append(body, 0)
		}
	}
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

// vp8x is a VP8X header's ten bytes: the flags, three reserved bytes, and the canvas less one in 24 bits each.
func vp8x(flags byte, w, h int) []byte {
	w, h = w-1, h-1
	return []byte{flags, 0, 0, 0, byte(w), byte(w >> 8), byte(w >> 16), byte(h), byte(h >> 8), byte(h >> 16)}
}

// iccProfile stands in for a colour profile of n bytes: the package never reads one.
func iccProfile(n int) []byte { return bytes.Repeat([]byte{0x42}, n) }

// simplePicture is a picture as this package keeps it, from a frame of n bytes of fill.
func simplePicture(n int, fill byte) []byte { return riff(webpChunk{"VP8 ", vp8Frame(n, fill)}) }

// chromeShape is a frame in the shape Chrome's screenshot writes.
func chromeShape(frame []byte) []byte {
	return riff(webpChunk{"VP8X", vp8x(vp8xICC, pictureWidth, pictureHeight)},
		webpChunk{"ICCP", iccProfile(456)}, webpChunk{"VP8 ", frame})
}

func TestChromesScreenshotIsServedAsItsFrameAlone(t *testing.T) {
	got, err := simpleWebP(chromePic)
	if err != nil {
		t.Fatalf("Chrome's own screenshot was refused: %v", err)
	}
	if !bytes.Equal(got, simplePic) {
		t.Fatalf("served %d bytes, want the simple form's %d, byte for byte", len(got), len(simplePic))
	}
	// * The frame itself is unchanged: only the wrapping goes.
	in, _ := riffChunks(chromePic)
	out, _ := riffChunks(got)
	if len(in) != 3 || len(out) != 1 || out[0].fourCC != "VP8 " || !bytes.Equal(in[2].data, out[0].data) {
		t.Errorf("the chunks went from %d to %d, or the frame changed", len(in), len(out))
	}
}

func TestThePictureAsKeptIsAcceptedUnchanged(t *testing.T) {
	if got, err := simpleWebP(simplePic); err != nil || !bytes.Equal(got, simplePic) {
		t.Errorf("the simple form came back as %d bytes, %v; want itself", len(got), err)
	}
	if !isSimpleWebP(simplePic) {
		t.Error("the simple form is not recognised as a picture this package serves")
	}
	// * Chrome's form is a picture to convert, never one to keep or serve as it came.
	if isSimpleWebP(chromePic) {
		t.Error("Chrome's form passes as a picture to serve")
	}
}

// Each shape Chrome writes comes out as the same simple file, a frame of odd length with its pad byte.
func TestTheSimpleFormIsWrittenExactly(t *testing.T) {
	for _, n := range []int{1, 2, 3, 1000, 1001} {
		frame := vp8Frame(n, 9)
		want := riff(webpChunk{"VP8 ", frame})
		for name, in := range map[string][]byte{
			"VP8X, ICCP, VP8": chromeShape(frame),
			"VP8X, VP8":       riff(webpChunk{"VP8X", vp8x(0, pictureWidth, pictureHeight)}, webpChunk{"VP8 ", frame}),
			"VP8":             want,
		} {
			got, err := simpleWebP(in)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s, a frame of %d bytes: %d bytes, %v; want %d", name, len(frame), len(got), err, len(want))
			}
		}
		if size := binary.LittleEndian.Uint32(want[4:8]); int(size) != len(want)-8 || len(want)%2 != 0 {
			t.Errorf("a frame of %d bytes: the file is %d bytes with a RIFF size of %d", len(frame), len(want), size)
		}
	}
}

// Everything else is refused: what a Chrome that a page took over could write instead (the review's M3).
func TestEveryOtherShapeIsRefused(t *testing.T) {
	frame := vp8Frame(100, 7)
	withTag := func(tag uint32) []byte {
		f := append([]byte(nil), frame...)
		f[0], f[1], f[2] = byte(tag), byte(tag>>8), byte(tag>>16)
		return f
	}
	sized := func(w, h uint16) []byte {
		f := append([]byte(nil), frame...)
		binary.LittleEndian.PutUint16(f[6:8], w)
		binary.LittleEndian.PutUint16(f[8:10], h)
		return f
	}
	vp8 := func(f []byte) webpChunk { return webpChunk{"VP8 ", f} }
	chromeX := func(flags byte) webpChunk { return webpChunk{"VP8X", vp8x(flags, pictureWidth, pictureHeight)} }
	icc := webpChunk{"ICCP", iccProfile(456)}
	badStart := append([]byte(nil), frame...)
	badStart[4] = 0x02
	reserved := vp8x(vp8xICC, pictureWidth, pictureHeight)
	reserved[2] = 1
	sizeUp := append([]byte(nil), simplePic...)
	binary.LittleEndian.PutUint32(sizeUp[4:8], uint32(len(sizeUp)-7))
	sizeDown := append([]byte(nil), simplePic...)
	binary.LittleEndian.PutUint32(sizeDown[4:8], uint32(len(sizeDown)-9))
	// A chunk that says it is longer than the file, with a RIFF size that agrees with the file.
	overlong := append([]byte(nil), simplePic...)
	binary.LittleEndian.PutUint32(overlong[16:20], uint32(len(overlong)))
	// An odd chunk with no pad byte: the RIFF size counts only what is there.
	unpadded := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), binary.LittleEndian.AppendUint32(nil, 101)...)
	unpadded = append(unpadded, vp8Frame(91, 3)...)
	binary.LittleEndian.PutUint32(unpadded[4:8], uint32(len(unpadded)-8))
	// Four bytes after the frame that the RIFF size counts: too short to be a chunk.
	counted := append(append([]byte(nil), simplePic...), 1, 2, 3, 4)
	binary.LittleEndian.PutUint32(counted[4:8], uint32(len(counted)-8))

	for name, b := range map[string][]byte{
		"nothing":                   nil,
		"eleven bytes":              []byte("RIFF\x00\x00\x00\x00WEB"),
		"a PNG":                     append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 40)...),
		"not RIFF":                  append([]byte("RIFX"), simplePic[4:]...),
		"not WEBP":                  append(append(append([]byte(nil), simplePic[:8]...), "WAVE"...), simplePic[12:]...),
		"a lossless picture (VP8L)": riff(webpChunk{"VP8L", bytes.Repeat([]byte{0x2f}, 64)}),
		// A frame's bytes behind another name: the name is checked, not only the bytes.
		"a VP8L chunk holding a lossy frame":   riff(webpChunk{"VP8L", frame}),
		"VP8X then VP8L holding a lossy frame": riff(chromeX(vp8xICC), icc, webpChunk{"VP8L", frame}),
		"VP8X then a lossless picture":         riff(chromeX(0), webpChunk{"VP8L", bytes.Repeat([]byte{0x2f}, 64)}),
		"an alpha chunk":                       riff(chromeX(0x10), webpChunk{"ALPH", []byte{0, 1, 2}}, vp8(frame)),
		"an alpha chunk after a profile":       riff(chromeX(vp8xICC|0x10), icc, webpChunk{"ALPH", []byte{0, 1, 2}}, vp8(frame)),
		"EXIF after the frame":                 riff(chromeX(vp8xICC|0x08), icc, vp8(frame), webpChunk{"EXIF", []byte("Exif")}),
		"EXIF and no profile":                  riff(chromeX(0x08), vp8(frame), webpChunk{"EXIF", []byte("Exif")}),
		"XMP after the frame":                  riff(chromeX(0x04), vp8(frame), webpChunk{"XMP ", []byte("<x:xmpmeta/>")}),
		"an animation":                         riff(chromeX(0x02), webpChunk{"ANIM", make([]byte, 6)}, webpChunk{"ANMF", make([]byte, 24)}),
		"the alpha flag with a profile":        riff(chromeX(vp8xICC|0x10), icc, vp8(frame)),
		"the EXIF flag with a profile":         riff(chromeX(vp8xICC|0x08), icc, vp8(frame)),
		"the XMP flag with a profile":          riff(chromeX(vp8xICC|0x04), icc, vp8(frame)),
		"the animation flag":                   riff(chromeX(vp8xICC|0x02), icc, vp8(frame)),
		"a reserved flag":                      riff(chromeX(vp8xICC|0x01), icc, vp8(frame)),
		"a reserved byte":                      riff(webpChunk{"VP8X", reserved}, icc, vp8(frame)),
		"the profile flag, no profile":         riff(chromeX(vp8xICC), vp8(frame)),
		"a profile, no profile flag":           riff(chromeX(0), icc, vp8(frame)),
		"a profile before VP8X":                riff(icc, chromeX(vp8xICC), vp8(frame)),
		"a profile over 4 KiB":                 riff(chromeX(vp8xICC), webpChunk{"ICCP", iccProfile(iccMax + 1)}, vp8(frame)),
		"a short VP8X":                         riff(webpChunk{"VP8X", vp8x(vp8xICC, pictureWidth, pictureHeight)[:9]}, icc, vp8(frame)),
		"a canvas 1281 wide":                   riff(webpChunk{"VP8X", vp8x(vp8xICC, 1281, pictureHeight)}, icc, vp8(frame)),
		"a canvas 801 high":                    riff(webpChunk{"VP8X", vp8x(vp8xICC, pictureWidth, 801)}, icc, vp8(frame)),
		"a frame 1281 wide":                    riff(vp8(sized(1281, pictureHeight))),
		"a frame 799 high":                     riff(vp8(sized(pictureWidth, 799))),
		"a frame that asks to upscale":         riff(vp8(sized(pictureWidth|0x4000, pictureHeight))),
		"a frame that is not a key frame":      riff(vp8(withTag(1 | 1<<4 | 1<<5))),
		"a frame that is not shown":            riff(vp8(withTag(1 << 5))),
		"a frame of version 4":                 riff(vp8(withTag(4<<1 | 1<<4 | 1<<5))),
		"a first partition of nothing":         riff(vp8(withTag(1 << 4))),
		"a first partition past the frame":     riff(vp8(withTag(1<<4 | uint32(len(frame)-9)<<5))),
		"a bad start code":                     riff(vp8(badStart)),
		"a frame shorter than its header":      riff(vp8(frame[:9])),
		"two frames":                           riff(vp8(frame), vp8(frame)),
		"a profile and two frames":             riff(chromeX(vp8xICC), icc, vp8(frame), vp8(frame)),
		"VP8X alone":                           riff(chromeX(vp8xICC), icc),
		"an unknown chunk":                     riff(chromeX(vp8xICC), webpChunk{"ICCQ", iccProfile(456)}, vp8(frame)),
		"the RIFF size one over":               sizeUp,
		"the RIFF size one under":              sizeDown,
		"a byte after the file":                append(append([]byte(nil), simplePic...), 0),
		"a byte after Chrome's file":           append(append([]byte(nil), chromePic...), 0),
		"a chunk past the end":                 overlong,
		"an odd chunk without its pad":         unpadded,
		"bytes after the frame, counted":       counted,
		"a chunk after the frame":              riff(vp8(frame), webpChunk{"JUNK", []byte("junk")}),
		"a chunk after Chrome's frame":         riff(chromeX(vp8xICC), icc, vp8(frame), webpChunk{"JUNK", []byte("junk")}),
	} {
		if out, err := simpleWebP(b); err == nil {
			t.Errorf("%s: accepted as %d bytes", name, len(out))
		}
		if isSimpleWebP(b) {
			t.Errorf("%s: passes as a picture to serve", name)
		}
	}
	// * The edge of the profile's bound is accepted.
	if _, err := simpleWebP(riff(chromeX(vp8xICC), webpChunk{"ICCP", iccProfile(iccMax)}, vp8(frame))); err != nil {
		t.Errorf("a profile of exactly 4 KiB: %v, want it accepted", err)
	}
}

// No cut of a real picture is accepted, and none makes the reader fail on its own.
func TestEveryCutOfARealPictureIsRefused(t *testing.T) {
	for _, pic := range [][]byte{chromePic, simplePic} {
		for i := 0; i < len(pic); i++ {
			if _, err := simpleWebP(pic[:i]); err == nil {
				t.Fatalf("the first %d of %d bytes were accepted", i, len(pic))
			}
		}
	}
}
