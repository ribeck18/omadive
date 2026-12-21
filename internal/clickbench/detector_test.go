package clickbench

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"testing"
)

func TestDetect(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1280, 800))
	var data bytes.Buffer
	encode := func() {
		t.Helper()
		data.Reset()
		if err := jpeg.Encode(&data, img, &jpeg.Options{Quality: 65}); err != nil {
			t.Fatal(err)
		}
	}
	encode()
	if _, _, err := Detect(data.Bytes()); err == nil {
		t.Fatal("empty frame produced a click")
	}
	box := image.Rect(1056, 35, 1096, 75)
	draw.Draw(img, box, image.NewUniform(color.RGBA{163, 255, 66, 255}), image.Point{}, draw.Src)
	encode()
	x, y, err := Detect(data.Bytes())
	if err != nil || math.Abs(float64(x)-841) > 3 || math.Abs(float64(y)-69) > 3 {
		t.Fatalf("normalized center = (%d, %d), %v", x, y, err)
	}
}
