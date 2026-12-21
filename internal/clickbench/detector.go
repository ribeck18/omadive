// Package clickbench implements the local, pixel-only control for Omadive's
// click benchmark. Its input is exactly the JPEG a remote model would see.
package clickbench

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
)

const Instruction = "Click the center of the bright lime square. Repeat as quickly as possible, exactly one left click for each new screenshot, until the timer expires. No narration."

// Detect returns the centroid of the lime pixels in Omadive's 0..1000 grid.
// No browser state, target sequence or geometry enters this calculation.
func Detect(data []byte) (nx, ny int, err error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return 0, 0, err
	}
	pic, ok := img.(*image.YCbCr)
	if !ok {
		return 0, 0, errors.New("expected color JPEG")
	}
	w, h := pic.Rect.Dx(), pic.Rect.Dy()
	var xsum, ysum, n int
	for y := 0; y < h; y += 2 {
		for x := 0; x < w; x += 2 {
			p := pic.YCbCrAt(x, y)
			if p.Y < 180 {
				continue
			}
			r, g, b := color.YCbCrToRGB(p.Y, p.Cb, p.Cr)
			if r > 110 && r < 205 && g > 225 && b < 120 {
				xsum += x
				ysum += y
				n++
			}
		}
	}
	if n < 4 {
		return 0, 0, errors.New("no lime target in frame")
	}
	return (1000*xsum + n*w/2) / (n * w), (1000*ysum + n*h/2) / (n * h), nil
}
