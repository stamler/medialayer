package core

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/hash"

	"github.com/stamler/medialayer/internal/library"
)

// Verify checks, file by file, that each of the app's secondaries holds
// what its primary holds: the same paths, sizes and whole-file SHA-1. It
// reads the app's settings and saved sign-ins and writes nothing to any
// folder. Hashes come from what each side already keeps where it can:
// the listing (Google Drive's SHA-1, Proton's, which the uploader
// recorded), or an SMB share's Host Helper inventory. A file on either
// side with none of those is read whole, up to VerifyOptions.ReadLimit bytes
// in all (a local folder is always read). An inventory's hashes are as
// fresh as the helper's last scan of a file of that size and time. A few
// matching files are then read from both sides and hashed, to check
// that each side's content matches the SHA-1s compared.

// Verify groups.
const (
	VerifySame      = "same"      // same path, size and SHA-1
	VerifySizeOnly  = "same-size" // same path and size; a SHA-1 is missing on one side
	VerifyDiffers   = "differs"   // same path, other size or SHA-1
	VerifyMissing   = "missing"   // on the primary, not on the secondary
	VerifyExtra     = "extra"     // on the secondary, not on the primary
	VerifyDuplicate = "duplicate" // more than one file of this path on a side
)

// VerifyOptions say what Verify checks.
type VerifyOptions struct {
	// Secondary is a secondary's id, its remote's name, or "" for all.
	Secondary string
	// Sample is how many of each secondary's files to download and hash.
	Sample int
	// ReadLimit is the most bytes of primary files read for a SHA-1 no
	// listing or inventory gave; past it, the rest stay unchecked.
	ReadLimit int64
	// SMBPassword gives an SMB server's password.
	SMBPassword func(host, port, user string) (string, error)
	// Progress hears what Verify is doing.
	Progress func(string)
}

// VerifyFile is one path's result.
type VerifyFile struct {
	Path                   string
	Group                  string
	PrimarySize, OtherSize int64
	PrimarySHA1, OtherSHA1 string
}

// VerifySample is one file downloaded from both sides and hashed.
type VerifySample struct {
	Path       string
	Size       int64
	Want       string // the primary's SHA-1, as found for the comparison
	Listed     string // the secondary's, as found for the comparison
	Got        string // the SHA-1 of what was read from the secondary
	GotPrimary string // the SHA-1 of what was read from the primary
	Err        string
	Duration   time.Duration
}

// OK reports whether both downloads matched the primary's SHA-1.
func (s VerifySample) OK() bool {
	return s.Err == "" && sameHex(s.Got, s.Want) && sameHex(s.GotPrimary, s.Want)
}

// VerifyResult is one secondary's check.
type VerifyResult struct {
	Secondary, SecondaryType   string
	Primary, PrimaryType       string
	PrimaryFiles, OtherFiles   int
	Counts                     map[string]int
	Bytes                      map[string]int64 // by the primary's size, or the secondary's for extra
	Files                      []VerifyFile     // every path but those Same, sorted
	Samples                    []VerifySample
	HashFrom                   map[string]int // where the primary's SHA-1s came from
	PrimaryRead, PrimaryUnread int64          // bytes read from the primary, and bytes left unread
	OtherHashFrom              map[string]int // the same for the secondary
	OtherRead, OtherUnread     int64
	Took                       time.Duration
	same                       []string // the primary's paths found Same
}

// Passed reports whether the secondary matched: nothing missing, extra,
// different or duplicated, every file checked by SHA-1, every sample
// matched, and the primary not empty.
func (r *VerifyResult) Passed() bool {
	for _, g := range []string{VerifySizeOnly, VerifyDiffers, VerifyMissing, VerifyExtra, VerifyDuplicate} {
		if r.Counts[g] > 0 {
			return false
		}
	}
	for _, s := range r.Samples {
		if !s.OK() {
			return false
		}
	}
	return r.PrimaryFiles > 0 && r.Counts[VerifySame] == r.PrimaryFiles
}

// Verify checks the secondaries of the app whose files are in dataDir,
// with its sign-ins encrypted under configKey ("" if they aren't). The
// app must not be running: a renewed Proton session is saved to the
// config, which the app reads too.
func Verify(ctx context.Context, dataDir, configKey string, o VerifyOptions) ([]*VerifyResult, error) {
	say := func(format string, a ...any) {
		if o.Progress != nil {
			o.Progress(fmt.Sprintf(format, a...))
		}
	}
	var st settings
	b, err := os.ReadFile(filepath.Join(dataDir, "settings.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("settings.json: %w", err)
	}
	if st.Folder == "" {
		return nil, errors.New("the app has no music folder")
	}
	if err := openConfig(filepath.Join(dataDir, "rclone.conf"), configKey); err != nil {
		return nil, err
	}
	primary := source{ID: "primary", Remote: st.PrimaryRemote, Folder: st.Folder}
	if primary.Remote == "" {
		primary.Remote = remoteName
	}
	var secs []source
	for _, s := range st.Secondaries {
		if o.Secondary == "" || o.Secondary == s.ID || o.Secondary == s.Remote {
			secs = append(secs, s)
		}
	}
	if len(secs) == 0 {
		return nil, fmt.Errorf("no secondary %q", o.Secondary)
	}

	if err := verifySMBPasswords(append([]source{primary}, secs...), o.SMBPassword); err != nil {
		return nil, err
	}
	// Verify only lists, looks up hashes and reads, so the folders are
	// used as opened: rclone's read-only wrapper would hide ListR, which
	// lists Drive in a few calls, and the flag that tells rclone's
	// partial uploads apart.
	pf, err := openSource(ctx, primary)
	if err != nil {
		return nil, fmt.Errorf("open the primary: %w", err)
	}
	defer shutdownFs(pf)
	say("listing the primary, %s", verifyName(primary))
	pl, err := listLibrary(ctx, pf, false)
	if err != nil {
		return nil, fmt.Errorf("list the primary: %w", err)
	}
	budget := &atomic.Int64{}
	budget.Store(o.ReadLimit)
	ph, err := hashesOf(ctx, pf, primary, pl, budget, "primary", say)
	if err != nil {
		return nil, err
	}

	var out []*VerifyResult
	for _, s := range secs {
		start := time.Now()
		sf, err := openSource(ctx, s)
		if err != nil {
			return out, fmt.Errorf("open %s: %w", verifyName(s), err)
		}
		say("listing %s", verifyName(s))
		sl, err := listLibrary(ctx, sf, false)
		if err != nil {
			shutdownFs(sf)
			return out, fmt.Errorf("list %s: %w", verifyName(s), err)
		}
		sh, err := hashesOf(ctx, sf, s, sl, budget, "secondary", say)
		if err != nil {
			shutdownFs(sf)
			return out, err
		}
		r := compareCopy(pl, ph, sl, sh, s.pathRules(), say)
		r.Primary, r.PrimaryType = verifyName(primary), verifyType(primary)
		r.Secondary, r.SecondaryType = verifyName(s), verifyType(s)
		r.HashFrom, r.PrimaryRead, r.PrimaryUnread = ph.from, ph.read, ph.unread
		r.OtherHashFrom, r.OtherRead, r.OtherUnread = sh.from, sh.read, sh.unread
		r.Samples = sampleCopy(ctx, r, pl, sl, ph, sh, s.pathRules(), o.Sample, say)
		r.Took = time.Since(start)
		shutdownFs(sf)
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("stopped before %s was checked: %w", verifyName(s), err)
		}
		out = append(out, r)
	}
	return out, nil
}

// openConfig installs the rclone config at path, encrypted with key,
// like setupConfig, but never sets an unreadable file aside: it fails.
func openConfig(path, key string) error {
	fs.GetConfig(context.Background()).AskPassword = false
	config.ClearConfigPassword()
	if err := config.SetConfigPath(path); err != nil {
		return err
	}
	if key != "" {
		if err := config.SetConfigPassword(key); err != nil {
			return fmt.Errorf("config key: %w", err)
		}
	}
	probe := &configfile.Storage{}
	if err := probe.Load(); err != nil && !errors.Is(err, config.ErrorConfigFileNotFound) {
		return fmt.Errorf("read the app's saved sign-ins: %w", err)
	}
	// A failed decrypt clears the key; it worked, but set it again as
	// setupConfig does.
	config.ClearConfigPassword()
	if key != "" {
		if err := config.SetConfigPassword(key); err != nil {
			return fmt.Errorf("config key: %w", err)
		}
	}
	configfile.Install()
	return nil
}

// verifySMBPasswords gives the core each SMB source's password.
func verifySMBPasswords(srcs []source, get func(host, port, user string) (string, error)) error {
	for _, s := range srcs {
		if s.sourceType() != smbType {
			continue
		}
		if _, ok := smbPassword(s.Remote); ok {
			continue
		}
		if get == nil {
			return ErrSMBNeedsPassword
		}
		port := config.GetValue(s.Remote, "port")
		if port == "" {
			port = "445"
		}
		p, err := get(config.GetValue(s.Remote, "host"), port, config.GetValue(s.Remote, "user"))
		if err != nil {
			return err
		}
		smbPasswords.Lock()
		smbPasswords.m[s.Remote] = p
		smbPasswords.Unlock()
	}
	return nil
}

func verifyName(s source) string {
	if s.Remote == "" || s.Remote == localPrimary {
		return s.Folder
	}
	return s.Remote + ":" + s.Folder
}

func verifyType(s source) string {
	if s.Remote == "" || s.Remote == localPrimary {
		return "local"
	}
	return s.sourceType()
}

func shutdownFs(f fs.Fs) {
	if sh, ok := f.(fs.Shutdowner); ok {
		_ = sh.Shutdown(context.Background())
	}
}

// sums are a folder's SHA-1s, by path.
type sums struct {
	sha1         map[string]string
	from         map[string]int // how many came from the listing, the inventory or reading
	read, unread int64
}

// hashesOf finds each listed file's SHA-1: as the cloud lists it, from
// an SMB share's Host Helper inventory, or by reading the file while
// budget lasts. A local folder is always read, as rclone's local
// backend reads a file for its hash anyway.
func hashesOf(ctx context.Context, f fs.Fs, s source, l *listing, budget *atomic.Int64, side string,
	say func(string, ...any)) (*sums, error) {
	hs := &sums{sha1: map[string]string{}, from: map[string]int{}}
	var mu sync.Mutex
	got := func(p, h, from string) {
		mu.Lock()
		hs.sha1[p], hs.from[from] = h, hs.from[from]+1
		mu.Unlock()
	}
	objs := make([]fs.Object, 0, len(l.files))
	for _, p := range sortedKeys(l.files) {
		objs = append(objs, l.files[p])
	}
	local := s.Remote == "" || s.Remote == localPrimary
	if s.sourceType() == smbType {
		say("reading the %s's Host Helper inventory", side)
		if inv := HostFacts(ctx, f, ""); inv != nil {
			var rest []fs.Object
			for _, o := range objs {
				if lf, _, ok := inv.Lookup(o.Remote(), o.Size(), o.ModTime(ctx)); ok && lf.Hashes.SHA1 != "" {
					got(o.Remote(), strings.ToLower(lf.Hashes.SHA1), "inventory")
				} else {
					rest = append(rest, o)
				}
			}
			objs = rest
		} else {
			say("the %s has no Host Helper inventory: its files are read for their SHA-1", side)
		}
	} else if !local && f.Hashes().Contains(hash.SHA1) {
		var rest []fs.Object
		err := forEach(ctx, objs, 8, func(o fs.Object) error {
			h, err := o.Hash(ctx, hash.SHA1)
			if err != nil {
				fs.Errorf(o, "hash: %v", err)
			}
			if h != "" {
				got(o.Remote(), strings.ToLower(h), "listing")
				return nil
			}
			mu.Lock()
			rest = append(rest, o)
			mu.Unlock()
			return nil
		})
		if err != nil {
			return nil, err
		}
		objs = rest
	}
	var want int64
	for _, o := range objs {
		want += o.Size()
	}
	if len(objs) > 0 {
		say("reading %d %s files (%s) for their SHA-1, up to the read limit", len(objs), side, fs.SizeSuffix(want))
	}
	err := forEach(ctx, objs, 4, func(o fs.Object) error {
		if budget.Add(-o.Size()) < 0 {
			budget.Add(o.Size())
			mu.Lock()
			hs.unread += o.Size()
			mu.Unlock()
			return nil
		}
		h, err := sha1Of(ctx, o)
		if err != nil {
			fs.Errorf(o, "read: %v", err)
			mu.Lock()
			hs.unread += o.Size()
			mu.Unlock()
			return nil
		}
		got(o.Remote(), h, "read")
		mu.Lock()
		hs.read += o.Size()
		mu.Unlock()
		return nil
	})
	return hs, err
}

// compareCopy compares the primary's listing with a secondary's, whose
// paths are matched under rules.
func compareCopy(pl *listing, ph *sums, sl *listing, sh *sums, rules library.PathRules,
	say func(string, ...any)) *VerifyResult {
	r := &VerifyResult{PrimaryFiles: len(pl.files), OtherFiles: len(sl.files) + len(sl.extra),
		Counts: map[string]int{}, Bytes: map[string]int64{}}
	add := func(f VerifyFile, size int64) {
		r.Counts[f.Group]++
		r.Bytes[f.Group] += size
		if f.Group != VerifySame {
			r.Files = append(r.Files, f)
		} else {
			r.same = append(r.same, f.Path)
		}
	}
	// The secondary's files by key; a key held by two files is a
	// duplicate there.
	byKey := map[string]fs.Object{}
	dupe := map[string]bool{}
	for p, o := range sl.files {
		k := rules.Key(p)
		if _, ok := byKey[k]; ok || sl.dupes[p] {
			dupe[k] = true
		}
		byKey[k] = o
	}
	for _, o := range sl.extra {
		dupe[rules.Key(o.Remote())] = true
	}
	say("comparing %d primary files with %d on the secondary", len(pl.files), len(sl.files))
	otherSHA := sh.sha1

	seen := map[string]bool{}
	for _, p := range sortedKeys(pl.files) {
		po := pl.files[p]
		k := rules.Key(p)
		f := VerifyFile{Path: p, PrimarySize: po.Size(), PrimarySHA1: ph.sha1[p]}
		switch {
		case pl.dupes[p] || dupe[k] || seen[k]:
			f.Group = VerifyDuplicate
		default:
			so, ok := byKey[k]
			if !ok {
				f.Group = VerifyMissing
				break
			}
			f.OtherSize, f.OtherSHA1 = so.Size(), otherSHA[so.Remote()]
			switch {
			case f.OtherSize != f.PrimarySize:
				f.Group = VerifyDiffers
			case f.PrimarySHA1 == "" || f.OtherSHA1 == "":
				f.Group = VerifySizeOnly
			case !sameHex(f.PrimarySHA1, f.OtherSHA1):
				f.Group = VerifyDiffers
			default:
				f.Group = VerifySame
			}
		}
		seen[k] = true
		add(f, po.Size())
	}
	for _, p := range sortedKeys(sl.files) {
		if k := rules.Key(p); !seen[k] {
			o := sl.files[p]
			add(VerifyFile{Path: p, Group: VerifyExtra, OtherSize: o.Size(), OtherSHA1: otherSHA[p]}, o.Size())
		}
	}
	sort.Slice(r.Files, func(i, j int) bool { return r.Files[i].Path < r.Files[j].Path })
	return r
}

// sampleCopy downloads n of the matching files, picked at random, from
// both sides, and checks what came back against the SHA-1s compared:
// so a cloud's recorded SHA-1 is checked against its content, whichever
// side the cloud is.
func sampleCopy(ctx context.Context, r *VerifyResult, pl, sl *listing, ph, sh *sums, rules library.PathRules, n int,
	say func(string, ...any)) []VerifySample {
	if n <= 0 {
		return nil
	}
	byKey := map[string]fs.Object{}
	for p, o := range sl.files {
		byKey[rules.Key(p)] = o
	}
	pool := append([]string(nil), r.same...)
	rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if len(pool) > n {
		pool = pool[:n]
	}
	var out []VerifySample
	for _, p := range pool {
		if ctx.Err() != nil {
			break
		}
		o, po := byKey[rules.Key(p)], pl.files[p]
		s := VerifySample{Path: p, Size: o.Size(), Want: ph.sha1[p], Listed: sh.sha1[o.Remote()]}
		say("reading %s (%s) from both sides", p, fs.SizeSuffix(o.Size()))
		start := time.Now()
		var errs []string
		var err error
		if s.GotPrimary, err = sha1Of(ctx, po); err != nil {
			errs = append(errs, "primary: "+err.Error())
		}
		if s.Got, err = sha1Of(ctx, o); err != nil {
			errs = append(errs, "secondary: "+err.Error())
		}
		s.Duration = time.Since(start)
		switch {
		case len(errs) > 0:
			s.Err = strings.Join(errs, "; ")
		case !sameHex(s.GotPrimary, s.Want) && !sameHex(s.Got, s.Want):
			s.Err = "neither side's content matches the primary's SHA-1"
		case !sameHex(s.GotPrimary, s.Want):
			s.Err = "the primary's content differs from its SHA-1"
		case !sameHex(s.Got, s.Want):
			s.Err = "the secondary's content differs from the primary's SHA-1"
		}
		out = append(out, s)
	}
	return out
}

func sha1Of(ctx context.Context, o fs.Object) (string, error) {
	rc, err := o.Open(ctx)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	h := sha1.New()
	n, err := io.Copy(h, rc)
	if err != nil {
		return "", err
	}
	if n != o.Size() {
		return "", fmt.Errorf("read %d bytes of %d", n, o.Size())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sameHex(a, b string) bool { return a != "" && strings.EqualFold(a, b) }

func sortedKeys(m map[string]fs.Object) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// forEach runs do on each object, n at a time, until ctx ends.
func forEach(ctx context.Context, objs []fs.Object, n int, do func(fs.Object) error) error {
	ch := make(chan fs.Object)
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range ch {
				if err := do(o); err != nil {
					once.Do(func() { first = err })
				}
			}
		}()
	}
	for _, o := range objs {
		if ctx.Err() != nil {
			break
		}
		ch <- o
	}
	close(ch)
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	return first
}
