//go:build windows

package stdio

func childProcessAlive(pid int) (bool, error) {
	return false, nil
}
