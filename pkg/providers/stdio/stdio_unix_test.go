//go:build !windows

package stdio

import (
	"errors"
	"syscall"
)

func childProcessAlive(pid int) (bool, error) {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return true, err
}
