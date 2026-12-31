package core

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"runtime"
	"testing"
)

// madeJPEG is a picture of the given kind with every coefficient zero: one
// Huffman code of one bit each, so the whole scan is zero bits. factors has the
// sampling of one component per byte, adobe is the colour transform of an
// Adobe segment (-1 = none).
func madeJPEG(w, h int, progressive bool, factors []byte, ids string, adobe int) []byte {
	var b bytes.Buffer
	segment := func(marker byte, body []byte) {
		b.Write([]byte{0xff, marker, byte((len(body) + 2) >> 8), byte(len(body) + 2)})
		b.Write(body)
	}
	b.Write([]byte{0xff, 0xd8})
	if adobe >= 0 {
		segment(0xee, append([]byte("Adobe\x00\x64\x00\x00\x00\x00"), byte(adobe)))
	}
	segment(0xdb, append([]byte{0}, bytes.Repeat([]byte{1}, 64)...))
	frame := []byte{8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), byte(len(factors))}
	maxH, maxV := 1, 1
	for i, f := range factors {
		frame = append(frame, ids[i], f, 0)
		maxH, maxV = max(maxH, int(f>>4)), max(maxV, int(f&15))
	}
	if progressive {
		segment(0xc2, frame)
	} else {
		segment(0xc0, frame)
	}
	for _, class := range []byte{0x00, 0x10} {
		segment(0xc4, append(append([]byte{class, 1}, make([]byte, 15)...), 0))
	}
	scan := []byte{byte(len(factors))}
	blocks := 0
	for i, f := range factors {
		scan = append(scan, ids[i], 0)
		n := int(f>>4) * int(f&15)
		if len(factors) == 1 {
			n = 1
		}
		blocks += n
	}
	if len(factors) == 1 {
		maxH, maxV = 1, 1
	}
	blocks *= ((w + 8*maxH - 1) / (8 * maxH)) * ((h + 8*maxV - 1) / (8 * maxV))
	if progressive {
		segment(0xda, append(scan, 0, 0, 0))
	} else {
		segment(0xda, append(scan, 0, 63, 0))
		blocks *= 2 // the end of block as well
	}
	b.Write(make([]byte, (blocks+7)/8))
	b.Write([]byte{0xff, 0xd9})
	return b.Bytes()
}

// madePNG is a picture of zeros, which Go can read but not write interlaced.
func madePNG(w, h, depth, colorType, channels int, interlaced bool) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(name string, body []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(body)))
		all := append([]byte(name), body...)
		b.Write(all)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(all))
	}
	head := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(w)), uint32(h))
	head = append(head, byte(depth), byte(colorType), 0, 0, 0)
	passes := [][4]int{{1, 1, 0, 0}}
	if interlaced {
		head[12] = 1
		passes = [][4]int{{8, 8, 0, 0}, {8, 8, 4, 0}, {4, 8, 0, 4}, {4, 4, 2, 0}, {2, 4, 0, 2}, {2, 2, 1, 0}, {1, 2, 0, 1}}
	}
	chunk("IHDR", head)
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	for _, p := range passes {
		pw, ph := (w-p[2]+p[0]-1)/p[0], (h-p[3]+p[1]-1)/p[1]
		if pw == 0 || ph == 0 {
			continue
		}
		row := make([]byte, 1+(pw*depth*channels+7)/8)
		for range ph {
			_, _ = zw.Write(row)
		}
	}
	_ = zw.Close()
	chunk("IDAT", z.Bytes())
	chunk("IEND", nil)
	return b.Bytes()
}

// H7: what the Go decoders really allocate is not more than the estimate by
// which a picture is let through.
func TestEstimateCoversWhatTheDecoderAllocates(t *testing.T) {
	const slack = 256 << 10 // tables, buffers of the reader
	samples := map[string][]byte{}
	for _, size := range [][2]int{{1001, 999}, {8, 40000}, {40000, 8}} {
		w, h := size[0], size[1]
		for name, k := range map[string]struct {
			factors []byte
			ids     string
			adobe   int
		}{
			"gray": {[]byte{0x11}, "\x01", -1}, "gray 2x2": {[]byte{0x22}, "\x01", -1},
			"444": {[]byte{0x11, 0x11, 0x11}, "\x01\x02\x03", -1}, "420": {[]byte{0x22, 0x11, 0x11}, "\x01\x02\x03", -1},
			"422": {[]byte{0x21, 0x11, 0x11}, "\x01\x02\x03", -1}, "440": {[]byte{0x12, 0x11, 0x11}, "\x01\x02\x03", -1},
			"411": {[]byte{0x41, 0x11, 0x11}, "\x01\x02\x03", -1}, "410": {[]byte{0x42, 0x11, 0x11}, "\x01\x02\x03", -1},
			"flex":      {[]byte{0x22, 0x21, 0x11}, "\x01\x02\x03", -1},
			"RGB":       {[]byte{0x11, 0x11, 0x11}, "RGB", -1},
			"Adobe RGB": {[]byte{0x11, 0x11, 0x11}, "\x01\x02\x03", 0},
			"CMYK":      {[]byte{0x11, 0x11, 0x11, 0x11}, "CMYK", 0},
			"CMYK 2x2":  {[]byte{0x22, 0x11, 0x11, 0x22}, "CMYK", 0},
			"YCbCrK":    {[]byte{0x11, 0x11, 0x11, 0x11}, "\x01\x02\x03\x04", 2},
			"YCbCrK 2":  {[]byte{0x22, 0x11, 0x11, 0x22}, "\x01\x02\x03\x04", 2},
		} {
			for _, progressive := range []bool{false, true} {
				samples[fmt.Sprintf("jpeg %s %dx%d progressive=%v", name, w, h, progressive)] = madeJPEG(w, h, progressive, k.factors, k.ids, k.adobe)
			}
		}
		for name, k := range map[string][3]int{ // depth, colour type, channels
			"gray1": {1, 0, 1}, "gray8": {8, 0, 1}, "gray16": {16, 0, 1}, "rgb8": {8, 2, 3}, "rgb16": {16, 2, 3},
			"gray alpha8": {8, 4, 2}, "gray alpha16": {16, 4, 2}, "rgba8": {8, 6, 4}, "rgba16": {16, 6, 4},
		} {
			for _, interlaced := range []bool{false, true} {
				samples[fmt.Sprintf("png %s %dx%d interlaced=%v", name, w, h, interlaced)] = madePNG(w, h, k[0], k[1], k[2], interlaced)
			}
		}
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})); err != nil {
			t.Fatal(err)
		}
		samples[fmt.Sprintf("png palette %dx%d", w, h)] = b.Bytes()
		b = bytes.Buffer{}
		if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
			t.Fatal(err)
		}
		samples[fmt.Sprintf("jpeg written by Go %dx%d", w, h)] = b.Bytes()
	}
	// An application segment behind fill bytes must not lead the reader astray.
	filled := madeJPEG(1001, 999, false, []byte{0x11, 0x11, 0x11}, "\x01\x02\x03", -1)
	samples["jpeg with fill bytes"] = append([]byte{0xff, 0xd8, 0xff}, filled[2:]...)

	for name, data := range samples {
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		img, _, err := image.Decode(bytes.NewReader(data))
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runtime.KeepAlive(img)
		used, estimate := int(after.TotalAlloc-before.TotalAlloc), decodedBytes(cfg, format, data)
		if used > estimate+slack {
			t.Errorf("%s: allocates %d, estimated %d", name, used, estimate)
		}
	}
}
