package mcp

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func shotBytes(t *testing.T, paint func(*image.RGBA)) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 320, 200))
	paint(img)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBlankShotSpotsAnEmptyDesktop(t *testing.T) {
	black := shotBytes(t, func(img *image.RGBA) {
		for y := 0; y < 200; y++ {
			for x := 0; x < 320; x++ {
				img.Set(x, y, color.RGBA{A: 255})
			}
		}
	})
	if !blankShot(black) {
		t.Fatal("a solid black screen should count as an empty desktop")
	}
	// The X cursor is only a few pixels; still an empty desktop.
	cursor := shotBytes(t, func(img *image.RGBA) {
		for y := 0; y < 200; y++ {
			for x := 0; x < 320; x++ {
				img.Set(x, y, color.RGBA{A: 255})
			}
		}
		for d := 0; d < 6; d++ {
			img.Set(160+d, 100+d, color.RGBA{R: 200, G: 200, B: 200, A: 255})
		}
	})
	if !blankShot(cursor) {
		t.Fatal("a screen with only the cursor is still an empty desktop")
	}
}

func TestBlankShotLeavesRealScreensAlone(t *testing.T) {
	real := shotBytes(t, func(img *image.RGBA) {
		for y := 0; y < 200; y++ {
			for x := 0; x < 320; x++ {
				img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 120, A: 255})
			}
		}
	})
	if blankShot(real) {
		t.Fatal("a screen with content must not be treated as an empty desktop")
	}
	// A white background with a block of content (common for web pages) isn't empty either.
	page := shotBytes(t, func(img *image.RGBA) {
		for y := 0; y < 200; y++ {
			for x := 0; x < 320; x++ {
				img.Set(x, y, color.RGBA{R: 250, G: 250, B: 250, A: 255})
			}
		}
		for y := 40; y < 160; y++ {
			for x := 40; x < 280; x++ {
				img.Set(x, y, color.RGBA{R: 30, G: 60, B: 200, A: 255})
			}
		}
	})
	if blankShot(page) {
		t.Fatal("white background plus a block of content is not an empty desktop")
	}
	if blankShot([]byte("not a png")) {
		t.Fatal("undecodable data must not be judged blank")
	}
}

func TestGetPathsCollectsOneAndMany(t *testing.T) {
	got, err := getPaths("a.txt", nil)
	if err != nil || len(got) != 1 || got[0] != "a.txt" {
		t.Fatalf("single path: %v %v", got, err)
	}
	got, err = getPaths("", []string{"a", "b", "a", " ", "c"})
	if err != nil || strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("multiple paths should be deduplicated and blanks dropped: %v %v", got, err)
	}
	got, err = getPaths("a", []string{"b", "a"})
	if err != nil || strings.Join(got, ",") != "a,b" {
		t.Fatalf("when both are given they should be merged and deduplicated: %v %v", got, err)
	}
	if _, err := getPaths("  ", nil); err == nil {
		t.Fatal("giving nothing should be an error")
	}
}
