//go:build !linux

package keryxstratum

import "errors"

func availableStorage(string) (uint64, error) {
	return 0, errors.New("PMN disk protection is available on Linux")
}
