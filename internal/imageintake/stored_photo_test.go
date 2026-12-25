package imageintake

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

// GYST-245 c3: the stored-photo profile. Generated images only.

// noisyPNG is 800x800 with noiseShare of its 8x8 blocks RGB noise (fixed seed)
// and the rest flat gray, so the JPEG size depends on the quality step.
func noisyPNG(t *testing.T, size int, noiseShare float64) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(245))
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for by := 0; by < size; by += 8 {
		for bx := 0; bx < size; bx += 8 {
			noisy := rng.Float64() < noiseShare
			for y := by; y < by+8; y++ {
				for x := bx; x < bx+8; x++ {
					c := color.RGBA{128, 128, 128, 255}
					if noisy {
						c = color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255}
					}
					img.Set(x, y, c)
				}
			}
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func jpegLen(t *testing.T, raw []byte, q int) int {
	t.Helper()
	src, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, src, &jpeg.Options{Quality: q}); err != nil {
		t.Fatal(err)
	}
	return b.Len()
}

// The ladder is what keeps a busy 800 px photo under 250000 bytes: without it
// the q85 encode is over the cap, so this fails if NormalizeAs only resizes.
func TestStoredPhotoLadderFitsTheByteCap(t *testing.T) {
	raw := noisyPNG(t, 800, 0.65)
	if n := jpegLen(t, raw, 85); n <= 250000 {
		t.Fatalf("fixture too easy: q85 is %d bytes", n)
	}
	if n := jpegLen(t, raw, 45); n > 250000 {
		t.Fatalf("fixture too hard: q45 is %d bytes", n)
	}
	out, err := NormalizeAs(raw, StoredPhoto)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 250000 {
		t.Fatalf("stored photo is %d bytes, cap is 250000", len(out))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 800 || cfg.Height != 800 {
		t.Fatalf("size %+v err %v", cfg, err)
	}
}

// A photo that does not fit even at the lowest quality is refused, not stored over the cap.
func TestStoredPhotoTooBigAfterResize(t *testing.T) {
	raw := noisyPNG(t, 800, 1.0)
	// A cap below what q45 can reach, so the whole ladder runs and still misses.
	if _, err := NormalizeAs(raw, Options{MaxEdge: 800, MaxBytes: 20000}); !errors.Is(err, ErrTooBigAfterResize) {
		t.Fatalf("want ErrTooBigAfterResize, got %v", err)
	}
}

// The long edge is 800, whatever the upload's size or orientation.
func TestStoredPhotoLongEdge800(t *testing.T) {
	for _, d := range [][2]int{{1200, 900}, {900, 1200}, {400, 300}} {
		var b bytes.Buffer
		if err := png.Encode(&b, gradient(d[0], d[1])); err != nil {
			t.Fatal(err)
		}
		out, err := NormalizeAs(b.Bytes(), StoredPhoto)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := jpeg.DecodeConfig(bytes.NewReader(out))
		long := max(cfg.Width, cfg.Height)
		want := min(800, max(d[0], d[1]))
		if long != want {
			t.Fatalf("%v: long edge %d, want %d", d, long, want)
		}
	}
}

// GYST-245: the camera profile is unchanged: 1024 px, q85, same bytes as Normalize.
func TestCameraProfileUnchangedByStoredPhoto(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, gradient(1600, 1200)); err != nil {
		t.Fatal(err)
	}
	a, err := Normalize(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	z, err := NormalizeAs(b.Bytes(), Options{})
	if err != nil || !bytes.Equal(a, z) {
		t.Fatal("zero Options must equal Normalize")
	}
	cfg, _ := jpeg.DecodeConfig(bytes.NewReader(a))
	if cfg.Width != 1024 {
		t.Fatalf("camera width %d, want 1024", cfg.Width)
	}
}
