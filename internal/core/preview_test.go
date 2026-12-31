package core

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// The service has a fixed limit of memory: a picture that would not fit when
// unpacked gets no preview, a photograph of a phone does.
func TestPreviewStaysWithinMemory(t *testing.T) {
	photo := func(w, h int) (cfg image.Config, data []byte) {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420), nil); err != nil {
			t.Fatal(err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		return cfg, b.Bytes()
	}
	cfg, small := photo(64, 48)
	if got := decodedBytes(cfg, "jpeg", small); got != 64*48*3/2 {
		t.Errorf("photograph: %d bytes", got)
	}
	progressive := bytes.Replace(small, []byte{0xff, 0xc0}, []byte{0xff, 0xc2}, 1)
	if got := decodedBytes(cfg, "jpeg", progressive); got != 5*64*48*3/2 {
		t.Errorf("progressive: %d bytes", got)
	}
	if got := decodedBytes(cfg, "jpeg", small[:20]); got != 16*64*48 {
		t.Errorf("not understood: %d bytes", got)
	}
	if got := decodedBytes(image.Config{ColorModel: color.NRGBAModel, Width: 10, Height: 10}, "png", nil); got != 400+16*10 {
		t.Errorf("png: %d bytes", got)
	}
	if testing.Short() {
		return
	}
	if _, big := photo(8160, 6120); mustPreview(t, big) == nil {
		t.Error("50 megapixels of a phone have no preview")
	}
	var b bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&b, image.NewNRGBA(image.Rect(0, 0, 8160, 6120))); err != nil {
		t.Fatal(err)
	}
	if mustPreview(t, b.Bytes()) != nil {
		t.Error("a picture of 200 MB was unpacked")
	}
}

func mustPreview(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := makePreview(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
