//go:build windows

package service

import (
	"os"
	"syscall"
)

// os.Root confines resolution. The caller compares the opened descriptor
// with the no-follow directory entry before reading any content.
func openSourceFile(dir *os.Root, name string) (*os.File, error) { return dir.Open(name) }
func linkedSource(file *os.File, _ os.FileInfo) bool {
	var info syscall.ByHandleFileInformation
	err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &info)
	return err != nil || info.NumberOfLinks != 1
}
