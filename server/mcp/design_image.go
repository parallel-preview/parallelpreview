package mcp

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
)

// design_image.go — the image the model sees in a draft tool result. A full-size PNG costs about 2,600 tokens
// per version, so the model gets a smaller JPEG. The original used for storage, the design API and the app is
// untouched; only the copy attached to the tool result is shrunk. It scales proportionally by width, not by
// the long edge: a draft with six phones is tall, and scaling by the long edge would make the text unreadable.
//
// The 640/1096 ratio is set so the smallest text stays readable (about 11px): a phones-only image 1096 wide
// becomes 640 (two per row, each about 304px wide); one with a desktop window, 1672 wide, becomes 976. Desktop
// window components use the same type scale as the phones, so at the same ratio their text is the same size.
// The smallest text, 22px (handwriting), becomes about 13px; 26px notes become about 15px.
// This thumbnail is also the image on the draft card in a chat client, viewed directly on a phone, so both
// phones side by side must be legible: the image keeps narrow margins (1096 wide rather than 1250) and still
// scales to 640 wide, which gives each phone about 14% more pixels, and costs about 14% more tokens.
// To save those tokens, set the ratio to 640.0/1250 (the image becomes 561 wide, text as with 1250-wide images).
const draftModelScale = 640.0 / 1096

const designModelJPEGQuality = 80

// modelImage shrinks a draft image into the JPEG the model sees, returning it with its new width and height.
// For an unrecognized format or when no shrinking is needed, ok is false and the original is attached as is.
func modelImage(data []byte) (out []byte, w, h int, ok bool) {
	src, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, false
	}
	b := src.Bounds()
	w = int(math.Round(float64(b.Dx()) * draftModelScale))
	if w <= 0 || w >= b.Dx() {
		return nil, 0, 0, false
	}
	h = max(1, int(math.Round(float64(b.Dy())*float64(w)/float64(b.Dx()))))
	// Fill a white background first (JPEG has no transparency), then shrink
	rgba := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(rgba, rgba.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, shrinkArea(rgba, w, h), &jpeg.Options{Quality: designModelJPEGQuality}); err != nil {
		return nil, 0, 0, false
	}
	return buf.Bytes(), w, h, true
}

// span is the source pixels one output pixel covers and their weights (coverage, summing to 1).
type span struct {
	first   int
	weights []float32
}

// areaSpans computes which source pixels each output pixel covers when shrinking: area averaging, so shrunk
// text has no jagged edges or missing strokes.
func areaSpans(src, dst int) []span {
	s := float64(src) / float64(dst)
	out := make([]span, dst)
	for i := range out {
		lo, hi := float64(i)*s, float64(i+1)*s
		first := int(lo)
		last := min(src-1, int(math.Ceil(hi))-1)
		ws := make([]float32, 0, last-first+1)
		for j := first; j <= last; j++ {
			cover := math.Min(hi, float64(j+1)) - math.Max(lo, float64(j))
			ws = append(ws, float32(cover/s))
		}
		out[i] = span{first: first, weights: ws}
	}
	return out
}

// shrinkArea shrinks an opaque RGBA image to w×h (shrink only, never enlarge).
func shrinkArea(src *image.RGBA, w, h int) *image.RGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	xs, ys := areaSpans(sw, w), areaSpans(sh, h)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	acc := make([]float32, w*3)
	for y, ysp := range ys {
		clear(acc)
		for k, wy := range ysp.weights {
			row := src.Pix[(ysp.first+k)*src.Stride:]
			for x, xsp := range xs {
				var r, g, bl float32
				for m, wx := range xsp.weights {
					p := (xsp.first + m) * 4
					r += float32(row[p]) * wx
					g += float32(row[p+1]) * wx
					bl += float32(row[p+2]) * wx
				}
				acc[x*3] += r * wy
				acc[x*3+1] += g * wy
				acc[x*3+2] += bl * wy
			}
		}
		out := dst.Pix[y*dst.Stride:]
		for x := 0; x < w; x++ {
			out[x*4] = clamp8(acc[x*3])
			out[x*4+1] = clamp8(acc[x*3+1])
			out[x*4+2] = clamp8(acc[x*3+2])
			out[x*4+3] = 255
		}
	}
	return dst
}

func clamp8(v float32) uint8 {
	switch {
	case v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(v + 0.5)
}
