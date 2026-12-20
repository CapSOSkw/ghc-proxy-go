// Package ghcli locates the user's GitHub CLI installation.
package ghcli

import (
	"os"
	"os/exec"
	"runtime"
)

// Path accounts for the minimal PATH provided by launchd.
func Path() string {
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("gh"); err != nil {
			for _, candidate := range []string{"/opt/homebrew/bin/gh", "/usr/local/bin/gh"} {
				if _, err := os.Stat(candidate); err == nil {
					return candidate
				}
			}
		}
	}
	return "gh"
}
