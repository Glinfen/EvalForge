package trace

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(f *os.File) (string, error) {
	s, e := f.Stat()
	if e != nil {
		return "", e
	}
	v := s.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", v.Dev, v.Ino), nil
}
