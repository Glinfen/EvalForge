package trace

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(f *os.File) (string, error) {
	var s syscall.ByHandleFileInformation
	e := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &s)
	return fmt.Sprintf("%d:%d:%d", s.VolumeSerialNumber, s.FileIndexHigh, s.FileIndexLow), e
}
