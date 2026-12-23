//go:build !linux || !cgo

package screen

import "image"

func fastJPEG(*image.RGBA, int) []byte { return nil }
