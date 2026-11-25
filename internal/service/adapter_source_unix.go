//go:build unix

package service

import (
	"os"
	"syscall"
)

// Fail closed when a path is exchanged for a symlink or FIFO after Lstat.
func openSourceFile(dir *os.Root, name string) (*os.File, error) {
	return dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
func linkedSource(_ *os.File, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return !ok || stat.Nlink != 1
}
