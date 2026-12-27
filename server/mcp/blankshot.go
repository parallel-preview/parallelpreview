package mcp

import (
	"bytes"
	"image"
	_ "image/png"
)

// blankshot.go — a screenshot of an empty desktop looks exactly like a crashed service: all black.
// The box's virtual screen only shows something when a window is actually open on it: declaring a web
// service doesn't mean a browser opened it, and with a phone attached the picture comes from the phone while
// the desktop stays empty. Returning an all-black image silently makes both the person and the agent think
// something broke.

// blankShot reports whether the PNG is a single solid color (sampled, not checked pixel by pixel).
func blankShot(png []byte) bool {
	img, _, err := image.Decode(bytes.NewReader(png))
	if err != nil {
		return false
	}
	b := img.Bounds()
	if b.Dx() < 8 || b.Dy() < 8 {
		return false
	}
	const steps = 24
	r0, g0, b0, _ := img.At(b.Min.X, b.Min.Y).RGBA()
	for i := 0; i <= steps; i++ {
		for j := 0; j <= steps; j++ {
			x := b.Min.X + (b.Dx()-1)*i/steps
			y := b.Min.Y + (b.Dy()-1)*j/steps
			r, g, bb, _ := img.At(x, y).RGBA()
			if !near(r, r0) || !near(g, g0) || !near(bb, b0) {
				return false
			}
		}
	}
	return true
}

// near tolerates small differences: the X cursor and anti-aliasing mean "all black" isn't 0 at every pixel.
func near(a, b uint32) bool {
	if a > b {
		a, b = b, a
	}
	return b-a < 0x0800
}

const blankShotHint = "this display has nothing on it — the box's virtual screen only shows windows someone opened on it. " +
	"Declaring a web service does not open a browser: use target=url with the service's address to render it, " +
	"or open a browser on DISPLAY=:99 yourself. With a phone attached the screen comes from the phone, so blank means the phone is off."
