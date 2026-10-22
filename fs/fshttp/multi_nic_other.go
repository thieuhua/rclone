//go:build !windows

package fshttp

import (
	"errors"
	"syscall"
)

func enumerateNICs() ([]nicInterface, error) {
	return nil, errors.New("multi-nic requires Windows")
}

func bindNIC(c syscall.RawConn, index uint32) error {
	return errors.New("multi-nic requires Windows")
}
