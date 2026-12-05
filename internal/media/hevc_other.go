//go:build !windows

package media

import (
	"context"
	"errors"
)

// InstallHEVC is Windows-only: the system players elsewhere decode HEVC
// without an extension.
func InstallHEVC(context.Context, bool, func(int)) (bool, error) {
	return false, errors.New("media: the HEVC extension install is Windows-only")
}
