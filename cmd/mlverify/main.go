// mlverify checks, file by file, that the Mac app's secondaries hold
// what its primary holds: the same paths, sizes and SHA-1. It reads the
// app's settings and saved sign-ins (whose key is in the keychain) and
// writes nothing to any folder. Quit MediaLayer first: a renewed Proton
// session is saved to the config the app uses too.
//
// No file is downloaded in full except a few samples, read from both
// sides: the SHA-1s come from what each side keeps (Google Drive's and
// Proton's listings, an SMB share's Host Helper inventory). A file with
// none of those, and every file on a local disk, is read, up to
// -read-limit in all.
//
//	mlverify -sample 5 -out ~/Desktop/verify.tsv
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/core"
)

func main() {
	home, _ := os.UserHomeDir()
	dataDir := flag.String("data", filepath.Join(home, "Library", "Application Support", "MediaLayer"), "the app's data folder")
	secondary := flag.String("secondary", "", "check only this secondary: its id or remote name (default: all)")
	sample := flag.Int("sample", 5, "how many of each secondary's files to download and hash")
	readLimit := flag.String("read-limit", "5G", "most primary bytes to read for SHA-1s no listing or inventory has")
	out := flag.String("out", "", "write every file that isn't the same to this .tsv file")
	noKey := flag.Bool("no-key", false, "the app's sign-ins aren't encrypted (no keychain key)")
	flag.Parse()

	var limit fs.SizeSuffix
	if err := limit.Set(*readLimit); err != nil {
		fail(fmt.Errorf("-read-limit: %w", err))
	}
	// pgrep exits 0 when MediaLayer runs and 1 when it doesn't.
	var exit *exec.ExitError
	switch err := exec.Command("pgrep", "-x", "MediaLayer").Run(); {
	case err == nil:
		fail(errors.New("MediaLayer is running: quit it first, as both would save Proton's renewed session"))
	case !errors.As(err, &exit) || exit.ExitCode() != 1:
		fail(fmt.Errorf("couldn't tell whether MediaLayer is running (pgrep: %v)", err))
	}
	key := ""
	if !*noKey {
		b, err := exec.Command("security", "find-generic-password", "-s", "MediaLayer", "-a", "Saved sign-ins key", "-w").Output()
		if err != nil {
			fail(fmt.Errorf("read the app's key from the keychain (allow access when macOS asks): %w", err))
		}
		key = strings.TrimRight(string(b), "\n")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fs.GetConfig(ctx).LogLevel = fs.LogLevelNotice

	rs, err := core.Verify(ctx, *dataDir, key, core.VerifyOptions{
		Secondary: *secondary, Sample: *sample, ReadLimit: int64(limit),
		SMBPassword: smbPassword,
		Progress:    func(s string) { fmt.Fprintf(os.Stderr, "  %s\n", s) },
	})
	// What was checked before an error is reported first.
	allPassed := err == nil
	for _, r := range rs {
		report(r)
		allPassed = allPassed && r.Passed()
	}
	if *out != "" && len(rs) > 0 {
		fail(write(*out, rs))
		fmt.Printf("\nEvery file that isn't the same is listed in %s.\n", *out)
	}
	fail(err)
	if !allPassed {
		os.Exit(1)
	}
}

func report(r *core.VerifyResult) {
	fmt.Printf("\n%s (%s) against the primary %s (%s), in %s; nothing was written\n\n",
		r.Secondary, r.SecondaryType, r.Primary, r.PrimaryType, r.Took.Round(1e9))
	fmt.Printf("  primary: %d files; secondary: %d files\n", r.PrimaryFiles, r.OtherFiles)
	hashes("primary", r.HashFrom, r.PrimaryRead, r.PrimaryUnread)
	hashes("secondary", r.OtherHashFrom, r.OtherRead, r.OtherUnread)
	if r.HashFrom["inventory"] > 0 {
		fmt.Println("  (an inventory's SHA-1s are as fresh as the Host Helper's last scan of each file)")
	}
	fmt.Println()
	for _, g := range []struct{ name, meaning string }{
		{core.VerifySame, "same path, size and SHA-1"},
		{core.VerifySizeOnly, "same path and size; no SHA-1 on one side to compare"},
		{core.VerifyDiffers, "same path; size or SHA-1 differs"},
		{core.VerifyMissing, "on the primary, not on the secondary"},
		{core.VerifyExtra, "on the secondary, not on the primary"},
		{core.VerifyDuplicate, "a path held by more than one file on a side"},
	} {
		if n := r.Counts[g.name]; n > 0 {
			fmt.Printf("  %-10s %7d files %10s   %s\n", g.name, n, fs.SizeSuffix(r.Bytes[g.name]), g.meaning)
		}
	}
	for i, f := range r.Files {
		if i == 0 {
			fmt.Println("\n  Not the same:")
		}
		if i == 30 {
			fmt.Printf("    ... and %d more (see -out)\n", len(r.Files)-30)
			break
		}
		fmt.Printf("    %-9s %s\n", f.Group, f.Path)
	}
	if len(r.Samples) > 0 {
		fmt.Println("\n  Read from both sides and hashed:")
	}
	for _, s := range r.Samples {
		status := "matches"
		if !s.OK() {
			status = "FAILED: " + s.Err
		}
		fmt.Printf("    %-8s %10s in %5s  %s\n", status, fs.SizeSuffix(s.Size), s.Duration.Round(1e8), s.Path)
	}
	if r.Passed() {
		fmt.Println("\n  PASSED: the secondary matches the primary file for file.")
	} else {
		fmt.Println("\n  NOT PASSED: see above.")
	}
}

func hashes(side string, from map[string]int, read, unread int64) {
	var parts []string
	for k, n := range from {
		parts = append(parts, fmt.Sprintf("%d from the %s", n, k))
	}
	sort.Strings(parts)
	fmt.Printf("  the %s's SHA-1s: %s", side, strings.Join(parts, ", "))
	if read > 0 {
		fmt.Printf(" (%s read)", fs.SizeSuffix(read))
	}
	if unread > 0 {
		fmt.Printf("; %s not read (past -read-limit or unreadable)", fs.SizeSuffix(unread))
	}
	fmt.Println()
}

func write(path string, rs []*core.VerifyResult) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	w.Comma = '\t'
	_ = w.Write([]string{"secondary", "group", "path", "primary_size", "secondary_size", "primary_sha1", "secondary_sha1"})
	for _, r := range rs {
		for _, x := range r.Files {
			_ = w.Write([]string{r.Secondary, x.Group, x.Path, fmt.Sprint(x.PrimarySize), fmt.Sprint(x.OtherSize),
				x.PrimarySHA1, x.OtherSHA1})
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// smbPassword reads the password the app saved for an SMB server, from
// the login keychain (MediaLayer's item, under the path /MediaLayer, or
// else Finder's), or SMB_PASSWORD.
func smbPassword(host, port, user string) (string, error) {
	if p := os.Getenv("SMB_PASSWORD"); p != "" {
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
		return "", fmt.Errorf("no saved password for %s on %s in the keychain (set SMB_PASSWORD): %w", user, host, err)
	}
	return strings.TrimRight(string(b), "\n"), nil
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "mlverify:", err)
		os.Exit(1)
	}
}
