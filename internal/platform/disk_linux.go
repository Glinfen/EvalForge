//go:build linux

package platform

import "golang.org/x/sys/unix"

func FreeDiskBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	return stat.Bavail * uint64(stat.Bsize), err
}
