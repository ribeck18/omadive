//go:build !linux

package screen

import (
	"context"
	"errors"
)

func captureWayland(context.Context, *output) error {
	return errors.New("persistent Wayland capture requires Linux")
}
