//go:build unix

package update

import (
	"os"
	"syscall"
)

// Keep the same PID for launchd and systemd.
func restart(exe string) error {
	return syscall.Exec(exe, os.Args, os.Environ())
}
