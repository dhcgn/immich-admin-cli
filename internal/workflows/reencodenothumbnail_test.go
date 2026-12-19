package workflows

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func segment(marker byte, payload string) []byte {
	n := len(payload) + 2
	return append([]byte{0xFF, marker, byte(n >> 8), byte(n)}, payload...)
}

func TestReencodeJPEGKeepsMetadata(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	img.Set(3, 3, color.White)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	enc := buf.Bytes()

	exif := segment(0xE1, "Exif\x00\x00fake-tiff")
	icc := segment(0xE2, "ICC_PROFILE\x00\x01\x01fake")
	mpf := segment(0xE2, "MPF\x00offsets")
	adobe := segment(0xEE, "Adobe\x00\x64\x00\x00\x00\x00\x01")
	com := segment(0xFE, "hello")
	var src []byte
	src = append(src, enc[:2]...)
	for _, s := range [][]byte{exif, icc, mpf, adobe, com} {
		src = append(src, s...)
	}
	src = append(src, enc[2:]...)

	got, err := ReencodeJPEG(src, 90)
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range [][]byte{exif, icc, com} {
		if !bytes.Contains(got, keep) {
			t.Errorf("metadata segment %q missing", keep[4:])
		}
	}
	for _, drop := range [][]byte{mpf, adobe} {
		if bytes.Contains(got, drop) {
			t.Errorf("segment %q should be dropped", drop[4:])
		}
	}
	if _, err := jpeg.Decode(bytes.NewReader(got)); err != nil {
		t.Errorf("re-encoded output does not decode: %v", err)
	}

	if _, err := ReencodeJPEG([]byte("not a jpeg"), 90); !errors.Is(err, ErrJPEGDecode) {
		t.Errorf("garbage input: want ErrJPEGDecode, got %v", err)
	}
}
