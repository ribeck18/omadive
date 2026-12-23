// Package screen captures and downscales screenshots quickly.
//
// grim is asked for a full-resolution PPM (cheap), which is streamed from its
// stdout; completed row bands are box-downscaled by worker goroutines while
// grim is still writing, then the result is JPEG encoded.
package screen

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"math/bits"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

// Options controls the output size and quality.
type Options struct {
	MaxWidth, MaxHeight int // default 1280x800
	Quality             int // default 70
}

// Timing is a per-stage breakdown of one Capture.
type Timing struct {
	Spawn   time.Duration // start grim, read header
	Read    time.Duration // read pixels (overlapped with downscale)
	Scale   time.Duration // time after last byte until downscale finished
	Encode  time.Duration // JPEG + hash
	Total   time.Duration
	SrcSize [2]int
}

// Shot is a captured, downscaled screenshot.
type Shot struct {
	JPEG          []byte
	Pixels        *image.RGBA // raw pixels in place of JPEG, only set by Snapshot. Read-only.
	Width, Height int         // image pixels sent to the model
	Monitor       hypr.Monitor
	Hash          uint64    // perceptual dHash for change detection
	Thumb         []byte    // ThumbW x ThumbH grayscale, for fine change detection (see Changed)
	StartedAt     time.Time // when the capture began: the screen is at least this new
	TakenAt       time.Time
	Timing        Timing
}

func (o Options) norm() Options {
	if o.MaxWidth <= 0 {
		o.MaxWidth = 1280
	}
	if o.MaxHeight <= 0 {
		o.MaxHeight = 800
	}
	if o.Quality <= 0 || o.Quality > 100 {
		o.Quality = 70
	}
	return o
}

// ToGlobal maps image pixels to global logical coordinates.
func (s *Shot) ToGlobal(px, py float64) (x, y float64) {
	lw, lh := s.Monitor.LogicalSize()
	return float64(s.Monitor.X) + px*lw/float64(s.Width),
		float64(s.Monitor.Y) + py*lh/float64(s.Height)
}

// ToGlobalNorm maps the 0..1000 grid used by streaming tools to Hyprland
// coordinates. Keep even the right and bottom edges on the captured output.
func (s *Shot) ToGlobalNorm(nx, ny float64) (x, y float64) {
	lw, lh := s.Monitor.LogicalSize()
	return float64(s.Monitor.X) + max(0, min(nx/1000*lw, lw-1)),
		float64(s.Monitor.Y) + max(0, min(ny/1000*lh, lh-1))
}

// FromGlobal maps global logical coordinates to image pixels.
func (s *Shot) FromGlobal(gx, gy float64) (px, py float64) {
	lw, lh := s.Monitor.LogicalSize()
	return (gx - float64(s.Monitor.X)) * float64(s.Width) / lw,
		(gy - float64(s.Monitor.Y)) * float64(s.Height) / lh
}

// Distance is the hamming distance between two hashes.
func Distance(a, b uint64) int { return bits.OnesCount64(a ^ b) }

// TargetSize computes the output size for a source size: fit within the max
// box, never upscale, keep aspect ratio.
func TargetSize(w, h int, opt Options) (int, int) {
	opt = opt.norm()
	if w <= opt.MaxWidth && h <= opt.MaxHeight {
		return w, h
	}
	sx := float64(opt.MaxWidth) / float64(w)
	sy := float64(opt.MaxHeight) / float64(h)
	s := sx
	if sy < s {
		s = sy
	}
	ow, oh := int(float64(w)*s+0.5), int(float64(h)*s+0.5)
	if ow < 1 {
		ow = 1
	}
	if oh < 1 {
		oh = 1
	}
	return ow, oh
}

var bufPool sync.Pool // *[]byte

func getBuf(n int) []byte {
	if p, ok := bufPool.Get().(*[]byte); ok && cap(*p) >= n {
		return (*p)[:n]
	}
	return make([]byte, n)
}

func putBuf(b []byte) { bufPool.Put(&b) }

// Capture grabs the monitor and returns a downscaled JPEG.
func Capture(ctx context.Context, mon hypr.Monitor, opt Options) (*Shot, error) {
	f, err := grabGrim(ctx, mon, opt)
	if err != nil {
		return nil, err
	}
	defer f.release()
	return f.encode(opt.norm().Quality)
}

// The stream only encodes frames that pass the change and rate gates.
func grabGrim(ctx context.Context, mon hypr.Monitor, opt Options) (*rawFrame, error) {
	opt = opt.norm()
	t0 := time.Now()
	cmd := exec.CommandContext(ctx, "grim", "-o", mon.Name, "-t", "ppm", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("screen: start grim: %w", err)
	}
	fail := func(err error) (*rawFrame, error) {
		cmd.Process.Kill()
		cmd.Wait()
		if s := bytes.TrimSpace(stderr.Bytes()); len(s) > 0 {
			return nil, fmt.Errorf("screen: %w: %s", err, s)
		}
		return nil, fmt.Errorf("screen: %w", err)
	}

	br := bufio.NewReaderSize(stdout, 1<<16)
	w, h, err := readPPMHeader(br)
	if err != nil {
		return fail(err)
	}
	var tm Timing
	tm.SrcSize = [2]int{w, h}
	tm.Spawn = time.Since(t0)

	ow, oh := TargetSize(w, h, opt)
	src := getBuf(w * h * 3)
	defer putBuf(src)
	dst := frameImage(ow, oh)

	// Pipelined: read row chunks, scale completed output rows concurrently.
	nw := runtime.GOMAXPROCS(0)
	if nw > 8 {
		nw = 8
	}
	type band struct{ y0, y1 int }
	bands := make(chan band, 64)
	var wg sync.WaitGroup
	for i := 0; i < nw; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range bands {
				downscaleRows(src, w, h, dst.Pix, dst.Stride, ow, oh, b.y0, b.y1)
			}
		}()
	}
	tRead := time.Now()
	const chunkRows = 32
	rowBytes := w * 3
	done := 0 // output rows dispatched
	var readErr error
	for y := 0; y < h && readErr == nil; {
		n := chunkRows
		if y+n > h {
			n = h - y
		}
		_, readErr = io.ReadFull(br, src[y*rowBytes:(y+n)*rowBytes])
		if readErr != nil {
			break
		}
		y += n
		// output rows whose source rows are all available
		avail := oh
		if y < h {
			avail = (y*oh - 0) / h // (oy+1)*h/oh <= y  <=>  oy+1 <= y*oh/h (floor ok)
		}
		for done < avail {
			end := done + 8
			if end > avail {
				end = avail
			}
			bands <- band{done, end}
			done = end
		}
	}
	close(bands)
	if readErr != nil {
		wg.Wait()
		return fail(fmt.Errorf("read pixels: %w", readErr))
	}
	tm.Read = time.Since(tRead)
	tScale := time.Now()
	wg.Wait()
	tm.Scale = time.Since(tScale)
	io.Copy(io.Discard, br)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("screen: grim: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}

	return &rawFrame{img: dst, Shot: Shot{
		Width: ow, Height: oh, Monitor: mon, StartedAt: t0,
		TakenAt: time.Now(), Timing: tm,
	}}, nil
}

// readPPMHeader parses a P6 header and leaves r at the first pixel byte.
func readPPMHeader(r *bufio.Reader) (w, h int, err error) {
	tok := func() (string, error) {
		var b []byte
		for {
			c, err := r.ReadByte()
			if err != nil {
				return "", err
			}
			if c == '#' { // comment to end of line
				if _, err := r.ReadString('\n'); err != nil {
					return "", err
				}
				continue
			}
			if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
				if len(b) > 0 {
					return string(b), nil
				}
				continue
			}
			b = append(b, c)
			if len(b) > 16 {
				return "", errors.New("bad PPM header")
			}
		}
	}
	magic, err := tok()
	if err != nil {
		return 0, 0, fmt.Errorf("ppm header: %w", err)
	}
	if magic != "P6" {
		return 0, 0, fmt.Errorf("ppm: bad magic %q", magic)
	}
	var vals [3]int
	for i := range vals {
		s, err := tok()
		if err != nil {
			return 0, 0, fmt.Errorf("ppm header: %w", err)
		}
		vals[i], err = strconv.Atoi(s)
		if err != nil || vals[i] <= 0 {
			return 0, 0, fmt.Errorf("ppm: bad header value %q", s)
		}
	}
	if vals[2] != 255 {
		return 0, 0, fmt.Errorf("ppm: unsupported maxval %d", vals[2])
	}
	return vals[0], vals[1], nil
}

// ParsePPM decodes a complete P6 buffer into packed RGB.
func ParsePPM(data []byte) (w, h int, rgb []byte, err error) {
	br := bufio.NewReader(bytes.NewReader(data))
	w, h, err = readPPMHeader(br)
	if err != nil {
		return
	}
	rgb = make([]byte, w*h*3)
	if _, err = io.ReadFull(br, rgb); err != nil {
		return 0, 0, nil, fmt.Errorf("ppm: short pixel data: %w", err)
	}
	return
}

// Downscale box-averages packed RGB (w x h) into an RGBA image (ow x oh)
// using all CPUs.
func Downscale(src []byte, w, h, ow, oh int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, ow, oh))
	nw := runtime.GOMAXPROCS(0)
	var wg sync.WaitGroup
	step := (oh + nw - 1) / nw
	for y := 0; y < oh; y += step {
		y1 := y + step
		if y1 > oh {
			y1 = oh
		}
		wg.Add(1)
		go func(a, b int) {
			defer wg.Done()
			downscaleRows(src, w, h, dst.Pix, dst.Stride, ow, oh, a, b)
		}(y, y1)
	}
	wg.Wait()
	return dst
}

// downscaleRows computes output rows [y0,y1). Each output pixel is the mean of
// the source box [ox*w/ow, (ox+1)*w/ow) x [oy*h/oh, (oy+1)*h/oh); the boxes
// partition the source exactly (area averaging with integer edges).
func downscaleRows(src []byte, w, h int, dst []byte, stride, ow, oh, y0, y1 int) {
	fx, fy := w/ow, h/oh
	exact := fx > 0 && fy > 0 && fx*ow == w && fy*oh == h
	var colSum []uint32
	if !exact {
		colSum = make([]uint32, w*3)
	}
	for oy := y0; oy < y1; oy++ {
		d := dst[oy*stride : oy*stride+ow*4]
		if exact && fx == 4 && fy == 4 {
			scale4(src, w, oy*4, d, ow)
			continue
		}
		sy0, sy1 := oy*h/oh, (oy+1)*h/oh
		if exact {
			area := uint32(fx * fy)
			half := area / 2
			for ox := 0; ox < ow; ox++ {
				var r, g, b uint32
				for sy := sy0; sy < sy1; sy++ {
					row := src[(sy*w+ox*fx)*3 : (sy*w+ox*fx+fx)*3]
					for i := 0; i < len(row); i += 3 {
						r += uint32(row[i])
						g += uint32(row[i+1])
						b += uint32(row[i+2])
					}
				}
				d[ox*4], d[ox*4+1], d[ox*4+2], d[ox*4+3] = byte((r+half)/area), byte((g+half)/area), byte((b+half)/area), 255
			}
			continue
		}
		for i := range colSum {
			colSum[i] = 0
		}
		for sy := sy0; sy < sy1; sy++ {
			row := src[sy*w*3 : (sy+1)*w*3]
			for i, v := range row {
				colSum[i] += uint32(v)
			}
		}
		nrows := uint32(sy1 - sy0)
		for ox := 0; ox < ow; ox++ {
			sx0, sx1 := ox*w/ow, (ox+1)*w/ow
			var r, g, b uint32
			for sx := sx0; sx < sx1; sx++ {
				r += colSum[sx*3]
				g += colSum[sx*3+1]
				b += colSum[sx*3+2]
			}
			area := nrows * uint32(sx1-sx0)
			half := area / 2
			d[ox*4], d[ox*4+1], d[ox*4+2], d[ox*4+3] = byte((r+half)/area), byte((g+half)/area), byte((b+half)/area), 255
		}
	}
}

// scale4 is the 4x4 fast path for one output row (source rows sy..sy+3).
func scale4(src []byte, w, sy int, d []byte, ow int) {
	r0 := src[(sy)*w*3 : (sy+1)*w*3]
	r1 := src[(sy+1)*w*3 : (sy+2)*w*3]
	r2 := src[(sy+2)*w*3 : (sy+3)*w*3]
	r3 := src[(sy+3)*w*3 : (sy+4)*w*3]
	for ox := 0; ox < ow; ox++ {
		o := ox * 12
		a, b, c, e := r0[o:o+12:o+12], r1[o:o+12:o+12], r2[o:o+12:o+12], r3[o:o+12:o+12]
		var s [3]uint32
		for k := 0; k < 12; k += 3 {
			s[0] += uint32(a[k]) + uint32(b[k]) + uint32(c[k]) + uint32(e[k])
			s[1] += uint32(a[k+1]) + uint32(b[k+1]) + uint32(c[k+1]) + uint32(e[k+1])
			s[2] += uint32(a[k+2]) + uint32(b[k+2]) + uint32(c[k+2]) + uint32(e[k+2])
		}
		p := d[ox*4 : ox*4+4 : ox*4+4]
		p[0], p[1], p[2], p[3] = byte((s[0]+8)>>4), byte((s[1]+8)>>4), byte((s[2]+8)>>4), 255
	}
}

// DHash computes a 64-bit difference hash from a 9x8 grayscale thumbnail.
func DHash(img *image.RGBA) uint64 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	var g [8][9]float64
	for ty := 0; ty < 8; ty++ {
		y0, y1 := ty*h/8, (ty+1)*h/8
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for tx := 0; tx < 9; tx++ {
			x0, x1 := tx*w/9, (tx+1)*w/9
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var sum, n float64
			// sample sparsely for speed
			ys, xs := (y1-y0+7)/8, (x1-x0+7)/8
			for y := y0; y < y1 && y < h; y += ys {
				for x := x0; x < x1 && x < w; x += xs {
					i := y*img.Stride + x*4
					sum += 0.299*float64(img.Pix[i]) + 0.587*float64(img.Pix[i+1]) + 0.114*float64(img.Pix[i+2])
					n++
				}
			}
			if n > 0 {
				g[ty][tx] = sum / n
			}
		}
	}
	var hash uint64
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			hash <<= 1
			if g[y][x] < g[y][x+1] {
				hash |= 1
			}
		}
	}
	return hash
}
