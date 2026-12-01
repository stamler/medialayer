// mlcompare takes stock of a folder of music against the library's
// primary, reading only: it writes nothing to either folder. It is the
// first step of bringing a source into the library
// (docs/consolidate.md): it reports what the other folder has that the
// primary lacks, what both have, and what differs.
//
// Each folder is a path on this computer, or an SMB share's folder as
// smb://user@host[:port]/share/folder. The password comes from
// SMB_PASSWORD, the macOS keychain (-keychain, Finder's saved one), or
// the terminal. A folder on this computer is read in full for audio
// hashes and tags; an SMB folder only through its host helper's
// inventory, if mlhost runs there, and otherwise by path and size.
//
//	mlcompare -primary smb://medialayer-ro@nas.example.ts.net/media/music \
//	          -other /Volumes/Disk/Music -out report.tsv
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/backend/smb"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"

	"github.com/stamler/medialayer/internal/core"
	"github.com/stamler/medialayer/internal/readonly"
)

func main() {
	primary := flag.String("primary", "", "the library's primary folder: a path, or smb://user@host/share/folder")
	other := flag.String("other", "", "the folder to compare with it")
	out := flag.String("out", "", "write every file's group to this file (.tsv, or .json for JSON)")
	keychain := flag.Bool("keychain", false, "read SMB passwords from the macOS keychain (Finder's saved ones)")
	readPrimary := flag.Bool("read-primary", false, "read the primary's files for audio hashes even over SMB (slow)")
	readOther := flag.Bool("read-other", false, "read the other folder's files even over SMB (slow)")
	flag.Parse()
	if *primary == "" || *other == "" {
		flag.Usage()
		os.Exit(2)
	}
	if *out != "" {
		fail(outside(*out, *primary, *other))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	go func() { <-ctx.Done(); stop() }() // a second Ctrl-C quits at once
	fs.GetConfig(ctx).LogLevel = fs.LogLevelNotice

	p, pRead, err := open(ctx, "primary", *primary, *keychain)
	fail(err)
	defer shutdown(p)
	o, oRead, err := open(ctx, "other", *other, *keychain)
	fail(err)
	defer shutdown(o)
	start := time.Now()
	res, err := core.Compare(ctx,
		core.CompareSide{Fs: p, Read: pRead || *readPrimary},
		core.CompareSide{Fs: o, Read: oRead || *readOther},
		func(s string) { fmt.Fprintf(os.Stderr, "  %s\n", s) })
	if ctx.Err() != nil {
		fail(fmt.Errorf("stopped before the comparison was done; nothing to report"))
	}
	fail(err)

	fmt.Printf("\n%s compared with the primary %s, in %s (nothing was written)\n\n", redact(*other), redact(*primary),
		time.Since(start).Round(time.Second))
	fmt.Printf("  primary: %d tracks; other folder: %d files\n\n", res.PrimaryFiles, res.OtherFiles)
	groups := []struct{ name, meaning string }{
		{core.CompareSame, "on the primary too, at the same path (audio checked)"},
		{core.CompareSameSize, "a file of the same path and size on the primary (audio not checked)"},
		{core.CompareRetagged, "same audio at the same path; tags or size differ"},
		{core.CompareElsewhere, "same audio at another path on the primary"},
		{core.CompareLikely, "no audio hash; tags and length match a primary track"},
		{core.CompareConflict, "same path, different audio"},
		{core.CompareChanged, "same path, other size; audio not known"},
		{core.CompareOnly, "nothing on the primary matches: what bringing it in would add"},
		{core.CompareUnread, "couldn't be read"},
		{core.CompareOther, "not music (covers, text, video...)"},
		{core.CompareOutside, "music outside its audio/music folder, not compared"},
	}
	for _, g := range groups {
		if n := res.Counts[g.name]; n > 0 {
			fmt.Printf("  %-14s %6d files %10s   %s\n", g.name, n, size(res.Bytes[g.name]), g.meaning)
		}
	}
	fmt.Printf("\n  %d primary tracks aren't in the other folder (by audio, or by path and size or tags where audio isn't known).\n", res.OnlyPrimary)
	for _, n := range res.Notes {
		fmt.Printf("\n  Note: %s\n", n)
	}
	if only := byAlbum(res, core.CompareOnly); len(only) > 0 {
		fmt.Printf("\nOnly in the other folder, by folder:\n")
		for i, a := range only {
			if i == 40 {
				fmt.Printf("  ... and %d more folders (see -out)\n", len(only)-40)
				break
			}
			fmt.Printf("  %4d  %s\n", a.n, a.dir)
		}
	}
	if *out != "" {
		fail(write(*out, res))
		fmt.Printf("\nEvery file is listed in %s.\n", *out)
	}
}

// open opens a folder read-only, and says whether it is cheap to read.
func open(ctx context.Context, what, where string, keychain bool) (fs.Fs, bool, error) {
	if !strings.HasPrefix(where, "smb://") {
		st, err := os.Stat(where)
		if err != nil || !st.IsDir() {
			return nil, false, fmt.Errorf("%s: %s is not a folder", what, where)
		}
		f, err := fs.NewFs(ctx, where)
		if err != nil {
			return nil, false, err
		}
		return readonly.Wrap(f), true, nil
	}
	u, err := url.Parse(where)
	if err != nil || u.User == nil || u.Host == "" {
		return nil, false, fmt.Errorf("%s: write it as smb://user@host/share/folder", what)
	}
	user, host, port := u.User.Username(), u.Hostname(), u.Port()
	if port == "" {
		port = "445"
	}
	pass, ok := u.User.Password()
	if !ok {
		var err error
		if pass, err = password(host, user, keychain); err != nil {
			return nil, false, err
		}
	}
	m := configmap.Simple{"host": host, "user": user, "port": port, "pass": obscure.MustObscure(pass)}
	ri, err := fs.Find("smb")
	if err != nil {
		return nil, false, err
	}
	for _, o := range ri.Options {
		if _, ok := m[o.Name]; !ok && o.Default != nil {
			m[o.Name] = fmt.Sprint(o.Default)
		}
	}
	// The logon tried once (a refused one retried can lock the account),
	// by a client whose one try is kept for good; then the client that
	// reads, with the usual retries for a link that drops now and then.
	share, _, _ := strings.Cut(strings.Trim(u.Path, "/"), "/")
	once, ci := fs.AddConfig(ctx)
	ci.LowLevelRetries = 1
	check, err := smb.NewFs(once, "mlcompare-"+what, share, m)
	if err == nil {
		_, err = check.List(once, "")
		shutdown(check)
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s: connect: %w", what, err)
	}
	f, err := smb.NewFs(ctx, "mlcompare-"+what, strings.Trim(u.Path, "/"), m)
	if err != nil {
		return nil, false, fmt.Errorf("%s: connect: %w", what, err)
	}
	return readonly.Wrap(f), false, nil
}

// password gets an SMB password: from SMB_PASSWORD, the keychain or the
// terminal.
func password(host, user string, keychain bool) (string, error) {
	if p := os.Getenv("SMB_PASSWORD"); p != "" {
		return p, nil
	}
	if keychain {
		out, err := exec.Command("security", "find-internet-password", "-s", host, "-a", user, "-w").Output()
		if err != nil {
			return "", fmt.Errorf("no password for %s on %s in the keychain (or access was denied): %w", user, host, err)
		}
		return strings.TrimRight(string(out), "\n"), nil
	}
	fmt.Fprintf(os.Stderr, "Password for %s on %s: ", user, host)
	p := config.ReadPassword()
	fmt.Fprintln(os.Stderr)
	return p, nil
}

type album struct {
	dir string
	n   int
}

// byAlbum counts a group's files by folder, largest first.
func byAlbum(res *core.Comparison, group string) []album {
	n := map[string]int{}
	for _, e := range res.Entries {
		if e.Group == group {
			dir := "."
			if i := strings.LastIndex(e.Path, "/"); i >= 0 {
				dir = e.Path[:i]
			}
			n[dir]++
		}
	}
	var out []album
	for d, k := range n {
		out = append(out, album{d, k})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].n != out[j].n {
			return out[i].n > out[j].n
		}
		return out[i].dir < out[j].dir
	})
	return out
}

func write(name string, res *core.Comparison) error {
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	if strings.HasSuffix(name, ".json") {
		enc := json.NewEncoder(f)
		enc.SetIndent("", "  ")
		err = enc.Encode(res)
	} else {
		_, err = fmt.Fprintln(f, "group\tpath\tsize\tprimary\tdetail")
		for _, e := range res.Entries {
			if err == nil {
				_, err = fmt.Fprintf(f, "%s\t%s\t%d\t%s\t%s\n", e.Group, e.Path, e.Size, e.Primary, e.Detail)
			}
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// outside refuses a report file inside a compared folder: the
// comparison writes nothing to them. A local folder is found by its
// identity, whatever the case or links of its path; an smb:// folder is
// refused where a mounted share would show it (/Volumes/<share>/<path>).
func outside(out string, folders ...string) error {
	o, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	var parents []string // the report's folder and those above it
	for d := filepath.Dir(o); ; d = filepath.Dir(d) {
		parents = append(parents, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for _, f := range folders {
		inside := false
		if u, err := url.Parse(f); err == nil && u.Scheme == "smb" {
			tail := strings.ToLower(strings.Trim(u.Path, "/"))
			for _, d := range parents {
				if tail != "" && strings.HasSuffix(strings.ToLower(filepath.ToSlash(d)), "/"+tail) {
					inside = true
				}
			}
		} else if fi, err := os.Stat(f); err == nil {
			for _, d := range parents {
				if di, err := os.Stat(d); err == nil && os.SameFile(fi, di) {
					inside = true
				}
			}
		}
		if inside {
			return fmt.Errorf("-out %s is inside %s, or where it may be mounted; write the report somewhere else", out, redact(f))
		}
	}
	return nil
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + " GB"
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	}
	if n >= 1<<10 {
		return strconv.FormatInt(n>>10, 10) + " KB"
	}
	return strconv.FormatInt(n, 10) + " B"
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "mlcompare:", err)
		os.Exit(1)
	}
}

func shutdown(f fs.Fs) {
	if s := f.Features().Shutdown; s != nil {
		_ = s(context.Background())
	}
}

// redact leaves a password out of an smb:// folder.
func redact(where string) string {
	if u, err := url.Parse(where); err == nil && u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.User(u.User.Username())
			return u.String()
		}
	}
	return where
}
