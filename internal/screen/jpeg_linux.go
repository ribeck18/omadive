//go:build cgo

package screen

/*
// libjpeg-turbo ships with grim on Arch. Load its stable TurboJPEG 2 ABI
// opportunistically so other distributions can still build without headers.
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>

static void *(*init_compress)(void);
static int (*encode_jpeg)(void *, const unsigned char *, int, int, int, int,
                          unsigned char **, unsigned long *, int, int, int);
static int (*destroy)(void *);
static void (*release)(unsigned char *);

static int load_turbojpeg(void) {
	void *lib = dlopen("libturbojpeg.so.0", RTLD_LOCAL | RTLD_LAZY);
	if (!lib) return 0;
	init_compress = dlsym(lib, "tjInitCompress");
	encode_jpeg = dlsym(lib, "tjCompress2");
	destroy = dlsym(lib, "tjDestroy");
	release = dlsym(lib, "tjFree");
	if (init_compress && encode_jpeg && destroy && release) return 1;
	dlclose(lib);
	return 0;
}

static unsigned char *compress_rgba(unsigned char *src, int w, int stride, int h,
                                   int quality, unsigned long *size) {
	enum { TJPF_RGBX = 2, TJSAMP_420 = 2, TJFLAG_FASTDCT = 2048 };
	void *handle = init_compress();
	if (!handle) return NULL;
	unsigned char *out = NULL;
	int status = encode_jpeg(handle, src, w, stride, h, TJPF_RGBX, &out, size,
	                         TJSAMP_420, quality, TJFLAG_FASTDCT);
	destroy(handle);
	if (!status) return out;
	if (out) release(out);
	return NULL;
}
static void free_jpeg(unsigned char *data) { release(data); }
*/
import "C"

import (
	"image"
	"sync"
	"unsafe"
)

var hasTurboJPEG = sync.OnceValue(func() bool { return C.load_turbojpeg() != 0 })

func fastJPEG(img *image.RGBA, quality int) []byte {
	if !hasTurboJPEG() || len(img.Pix) == 0 {
		return nil
	}
	var size C.ulong
	p := C.compress_rgba((*C.uchar)(&img.Pix[0]), C.int(img.Rect.Dx()), C.int(img.Stride),
		C.int(img.Rect.Dy()), C.int(quality), &size)
	if p == nil {
		return nil
	}
	defer C.free_jpeg(p)
	return C.GoBytes(unsafe.Pointer(p), C.int(size))
}
