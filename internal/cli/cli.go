// Package cli holds what MediaLayer's command-line tools share.
package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/rclone/rclone/fs/config"
)

// SMBPassword gets an SMB password for the command-line tools: from
// SMB_PASSWORD; with keychain, from the login keychain (the app's item,
// under the path /MediaLayer, or else Finder's); otherwise typed at the
// terminal.
func SMBPassword(host, port, user string, keychain bool) (string, error) {
	if p := os.Getenv("SMB_PASSWORD"); p != "" {
		return p, nil
	}
	if !keychain {
		fmt.Fprintf(os.Stderr, "Password for %s on %s: ", user, host)
		p := config.ReadPassword()
		fmt.Fprintln(os.Stderr)
		return p, nil
	}
	b, err := exec.Command("security", "find-internet-password", "-s", host, "-a", user, "-P", port,
		"-p", "/MediaLayer", "-r", "smb ", "-w").Output()
	if err != nil {
		// As the app does: Finder's own item, which names no port for 445.
		args := []string{"find-internet-password", "-s", host, "-a", user, "-r", "smb ", "-w"}
		if port != "445" {
			args = append(args, "-P", port)
		}
		b, err = exec.Command("security", args...).Output()
	}
	if err != nil {
		return "", fmt.Errorf("no saved password for %s on %s in the keychain, or access was denied (set SMB_PASSWORD): %w", user, host, err)
	}
	return strings.TrimRight(string(b), "\n"), nil
}
