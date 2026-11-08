//go:build !linux

package platform

import "errors"

func FreeDiskBytes(string) (uint64, error) { return 0, errors.New("worker disk probe requires Linux") }
