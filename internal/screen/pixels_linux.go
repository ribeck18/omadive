package screen

import (
	"encoding/binary"
	"image"
	"runtime"
	"sync"
)

// wl_shm format is ARGB/XRGB for 0/1, otherwise a DRM fourcc. The shifts
// select the high eight bits of each component on 10-bit displays.
func pixelShifts(format uint32) (red, green, blue uint, ok bool) {
	switch format {
	case 0, 1: // ARGB8888, XRGB8888
		return 16, 8, 0, true
	case 0x34324241, 0x34324258: // ABGR8888, XBGR8888
		return 0, 8, 16, true
	case 0x30335241, 0x30335258: // ARGB2101010, XRGB2101010
		return 22, 12, 2, true
	case 0x30334241, 0x30334258: // ABGR2101010, XBGR2101010
		return 2, 12, 22, true
	}
	return 0, 0, 0, false
}

func validFormat(format uint32) bool {
	_, _, _, ok := pixelShifts(format)
	return ok
}

// Fit in logical orientation, then shrink before rotating to avoid a second
// full-resolution buffer. Use the frame's own wl_output.transform because
// some compositors already rotate the image before sending it.
func (w *wayland) scaledImage(opts Options) *image.RGBA {
	width, height := int(w.width), int(w.height)
	ow, oh := TargetSize(width, height, opts)
	if w.transform&1 != 0 {
		oh, ow = TargetSize(height, width, opts)
	}
	img := frameImage(ow, oh)
	scalePixels(w.pixels, width, height, w.format, img)
	if w.transform == 0 {
		return img
	}

	// Walk the source in the inverse direction of the buffer transform.
	dx, dy := 4, img.Stride
	if w.transform&1 != 0 {
		ow, oh, dx, dy = oh, ow, dy, dx
	}
	switch w.transform {
	case 1, 4:
		dx = -dx
	case 2, 7:
		dx, dy = -dx, -dy
	case 3, 6:
		dy = -dy
	}
	dst := frameImage(ow, oh)
	start := -min(0, dx)*(ow-1) - min(0, dy)*(oh-1)
	for y := range oh {
		i := start + y*dy
		row := dst.Pix[y*dst.Stride : (y+1)*dst.Stride]
		for len(row) >= 4 {
			copy(row[:4], img.Pix[i:i+4])
			i += dx
			row = row[4:]
		}
	}
	scaledImages.Put(img)
	return dst
}

// Fuse format conversion with box filtering. Read directly from wl_shm and
// keep only the small destination image after the compositor reuses the buffer.
func scalePixels(src []byte, w, h int, format uint32, dst *image.RGBA) {
	red, green, blue, _ := pixelShifts(format)
	ow, oh := dst.Rect.Dx(), dst.Rect.Dy()
	var wg sync.WaitGroup
	step := (oh-1)/min(runtime.GOMAXPROCS(0), 8) + 1
	for y := 0; y < oh; y += step {
		wg.Go(func() {
			end := min(y+step, oh)
			if w == ow && h == oh {
				convertRows(src[y*w*4:end*w*4], dst.Pix[y*dst.Stride:end*dst.Stride], red, green, blue)
				return
			}
			if green == 8 && (w == 4*ow && h == 4*oh || w == 2*ow && h == 2*oh) {
				shrinkRows(src, w, w/ow, dst, y, end, red, blue)
				return
			}
			for oy := y; oy < end; oy++ {
				row := dst.Pix[oy*dst.Stride : (oy+1)*dst.Stride]
				y0, y1 := oy*h/oh, (oy+1)*h/oh
				for ox := 0; ox < ow; ox++ {
					x0, x1 := ox*w/ow, (ox+1)*w/ow
					var r, g, b uint32
					for sy := y0; sy < y1; sy++ {
						pixels := src[(sy*w+x0)*4 : (sy*w+x1)*4]
						for len(pixels) >= 4 {
							v := binary.LittleEndian.Uint32(pixels)
							r += (v >> red) & 255
							g += (v >> green) & 255
							b += (v >> blue) & 255
							pixels = pixels[4:]
						}
					}
					n := uint32((x1 - x0) * (y1 - y0))
					p := row[ox*4 : ox*4+4]
					p[0], p[1], p[2], p[3] = byte((r+n/2)/n), byte((g+n/2)/n), byte((b+n/2)/n), 255
				}
			}
		})
	}
	wg.Wait()
}

func convertRows(src, dst []byte, red, green, blue uint) {
	for len(src) >= 4 {
		v := binary.LittleEndian.Uint32(src)
		dst[0], dst[1], dst[2], dst[3] = byte(v>>red), byte(v>>green), byte(v>>blue), 255
		src, dst = src[4:], dst[4:]
	}
}

// A 5K display normally scales down by exactly 4x. Sum two 8-bit pixels
// at once in independent 16-bit lanes, then merge and round each component.
func shrinkRows(src []byte, w, factor int, dst *image.RGBA, y0, y1 int, red, blue uint) {
	const mask = 0x00ff00ff00ff00ff
	shift := uint(factor) // log2(factor * factor) for 2x and 4x only
	half := uint32(factor * factor / 2)
	for oy := y0; oy < y1; oy++ {
		row := dst.Pix[oy*dst.Stride : (oy+1)*dst.Stride]
		for x := 0; x < w; x += factor {
			var rb, g uint64
			for sy := oy * factor; sy < (oy+1)*factor; sy++ {
				line := src[(sy*w+x)*4 : (sy*w+x+factor)*4]
				for len(line) >= 8 {
					v := binary.LittleEndian.Uint64(line)
					rb += v & mask
					g += (v >> 8) & mask
					line = line[8:]
				}
			}
			chroma := uint32(rb) + uint32(rb>>32)
			r := ((chroma>>red)&0xffff + half) >> shift
			b := ((chroma>>blue)&0xffff + half) >> shift
			green := ((uint32(g)+uint32(g>>32))&0xffff + half) >> shift
			row[0], row[1], row[2], row[3] = byte(r), byte(green), byte(b), 255
			row = row[4:]
		}
	}
}
