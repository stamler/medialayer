package library

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/walk"
)

// The driver: one Sync from listings to a done plan.

// SettleTime is how far apart two listings must be for a file to be
// Settled (rule 3).
const SettleTime = 2 * time.Minute

// Settle remembers what each listing showed, to tell when a file is
// Settled and when a Library file has been gone long enough. It is kept
// on the device; the zero value is ready.
type Settle struct {
	mu   sync.Mutex
	Seen map[string]map[string]Seen      `json:"seen"` // source -> path -> when first seen as it is
	Gone map[string]map[string]time.Time `json:"gone"`
}

// Seen is one file as the listings showed it.
type Seen struct {
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	Since time.Time `json:"since"`
}

// observe records a listing and marks each file Settled or not.
func (st *Settle) observe(src string, files []File, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.Seen == nil {
		st.Seen = map[string]map[string]Seen{}
	}
	old := st.Seen[src]
	next := map[string]Seen{}
	for i := range files {
		f := &files[i]
		s, ok := old[f.Path]
		if !ok || s.Size != f.Size || !s.MTime.Equal(f.ModTime) {
			s = Seen{Size: f.Size, MTime: f.ModTime, Since: now}
		}
		next[f.Path] = s
		f.Settled = now.Sub(s.Since) >= SettleTime
	}
	st.Seen[src] = next
}

// absent records which Library Paths a listing of the Primary lacks,
// and returns those gone for less than SettleTime.
func (st *Settle) absent(src string, c *Catalog, files []File, now time.Time) map[string]bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.Gone == nil {
		st.Gone = map[string]map[string]time.Time{}
	}
	listed := map[string]bool{}
	for _, f := range files {
		listed[PrimaryKey(f.Path)] = true
	}
	old := st.Gone[src]
	next := map[string]time.Time{}
	out := map[string]bool{}
	for _, t := range c.Tracks {
		if t.State == Missing || listed[PrimaryKey(t.Path)] {
			continue
		}
		since, ok := old[t.Path]
		if !ok {
			since = now
		}
		next[t.Path] = since
		if now.Sub(since) < SettleTime {
			out[t.Path] = true
		}
	}
	st.Gone[src] = next
	return out
}

// Facts gives what an Inventory knows about a file (R20). ok is false
// when it has no current row. fresh says the Inventory's scan started
// after the listing was made.
type Facts interface {
	Lookup(path string, size int64, mtime time.Time) (f File, fresh, ok bool)
}

// SourceConfig is a Source of the Library on this device.
type SourceConfig struct {
	ID         string
	Fs         fs.Fs // nil when MediaLayer can't find it (rule 2)
	Rules      PathRules
	Writable   bool
	Rank       int
	ImportsOff bool
	FirstSync  bool
	// ImportsToday and ImportsApproved are kept by the caller.
	ImportsToday    int
	ImportsApproved bool
	ClockOK         bool
	Inventory       Facts // nil without one
	// TrustListedSHA1 is false for Proton Drive, where the program that
	// uploaded a file recorded its SHA-1 (Part 5, "The Catalog").
	TrustListedSHA1 bool
}

// Syncer does Syncs of one Library.
type Syncer struct {
	Catalog     *Catalog
	Primary     SourceConfig
	Secondaries []SourceConfig
	Prober      Prober
	Settle      *Settle
	Device      string
	Writer      bool
	Now         func() time.Time
	// OutsideChanges, AcceptChanges, RestoreOld and ContinueFewer are
	// passed to the plan (Input).
	OutsideChanges                           int
	AcceptChanges, RestoreOld, ContinueFewer bool
}

// maxFactRounds is how many times a Sync reads the files the plan asks
// about and plans again.
const maxFactRounds = 4

// Plan lists each Source and plans a Sync, reading the files whose facts
// the plan needs.
func (s *Syncer) Plan(ctx context.Context) (*Plan, Input, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if s.Settle == nil {
		s.Settle = &Settle{}
	}
	in := Input{Writer: s.Writer, Device: s.Device, Now: now(), Catalog: s.Catalog,
		OutsideChanges: s.OutsideChanges, AcceptChanges: s.AcceptChanges, RestoreOld: s.RestoreOld,
		ContinueFewer: s.ContinueFewer}
	in.Primary = s.list(ctx, s.Primary, true, in.Now)
	if in.Primary.Online && in.Primary.Complete {
		in.Primary.Absent = s.Settle.absent(s.Primary.ID, s.Catalog, in.Primary.Files, in.Now)
	}
	for _, sc := range s.Secondaries {
		in.Secondaries = append(in.Secondaries, s.list(ctx, sc, false, in.Now))
	}
	var pl *Plan
	for round := 0; ; round++ {
		pl = MakePlan(in)
		need := pl.Of(OpNeedFacts)
		if len(need) == 0 || round == maxFactRounds {
			break
		}
		read := 0
		for _, a := range need {
			if s.probe(ctx, &in, a.Source, a.Path) {
				read++
			}
		}
		if read == 0 {
			break
		}
	}
	return pl, in, nil
}

// Sync plans and does one Sync. It saves nothing: the caller keeps the
// plan's Catalog when the error is nil.
func (s *Syncer) Sync(ctx context.Context) (*Plan, *Result, error) {
	pl, _, err := s.Plan(ctx)
	if err != nil {
		return nil, nil, err
	}
	if pl.Stopped {
		return pl, nil, nil
	}
	env := Env{Fs: map[string]fs.Fs{}, Prober: s.Prober, Now: s.Now}
	for _, sc := range append([]SourceConfig{s.Primary}, s.Secondaries...) {
		if sc.Fs != nil {
			env.Fs[sc.ID] = sc.Fs
		}
	}
	res, err := Apply(ctx, env, pl, s.Primary.ID)
	return pl, res, err
}

func (s *Syncer) config(id string) *SourceConfig {
	if s.Primary.ID == id {
		return &s.Primary
	}
	for i := range s.Secondaries {
		if s.Secondaries[i].ID == id {
			return &s.Secondaries[i]
		}
	}
	return nil
}

// probe reads one file of the input, and fills in its facts. It returns
// false when the file can't be read.
func (s *Syncer) probe(ctx context.Context, in *Input, src, p string) bool {
	sc := s.config(src)
	if sc == nil || sc.Fs == nil {
		return false
	}
	o, err := sc.Fs.NewObject(ctx, p)
	if err != nil {
		return false
	}
	got, err := s.Prober.Probe(ctx, o)
	if err != nil {
		fs.Errorf(o, "read: %v", err)
		return false
	}
	set := func(f *File) {
		f.Hashes = f.Hashes.Merge(got.Hashes)
		if got.Hashes.SHA256 != "" {
			f.Hashes.SHA256 = got.Hashes.SHA256
		}
		f.Format, f.AudioHash, f.Decodes, f.Fresh = got.Format, got.AudioHash, got.Decodes, true
		if f.Decodes == Unknown {
			f.Decodes = No
		}
		if got.Tags != nil {
			f.Tags = got.Tags
		}
	}
	for _, sp := range append([]*Source{in.Primary}, in.Secondaries...) {
		if sp.ID != src {
			continue
		}
		for i := range sp.Files {
			if sp.Files[i].Path == p {
				set(&sp.Files[i])
				return true
			}
		}
	}
	return false
}

// list lists one Source: its files, its Trash, and its .medialayer.
func (s *Syncer) list(ctx context.Context, sc SourceConfig, primary bool, now time.Time) *Source {
	src := &Source{ID: sc.ID, Rules: sc.Rules, Writable: sc.Writable, Rank: sc.Rank, ImportsOff: sc.ImportsOff,
		FirstSync: sc.FirstSync, ImportsToday: sc.ImportsToday, ImportsApproved: sc.ImportsApproved,
		ClockOK: sc.ClockOK}
	if sc.Fs == nil {
		return src
	}
	if _, err := sc.Fs.List(ctx, ""); err != nil {
		if errors.Is(err, fs.ErrorDirNotFound) {
			return src // missing: offline (rule 2), never written elsewhere
		}
		src.Online, src.ListErr = true, err
		return src
	}
	src.Online = true
	hashes := sc.Fs.Hashes()
	listHash := !sc.Fs.Features().SlowHash
	err := walk.ListR(ctx, sc.Fs, "", true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			o, ok := e.(fs.Object)
			if !ok {
				continue
			}
			p := o.Remote()
			f := File{Path: p, Size: o.Size(), ModTime: o.ModTime(ctx)}
			if listHash {
				if hashes.Contains(hash.SHA1) && sc.TrustListedSHA1 {
					f.Hashes.SHA1, _ = o.Hash(ctx, hash.SHA1)
				}
				if hashes.Contains(hash.MD5) {
					f.Hashes.MD5, _ = o.Hash(ctx, hash.MD5)
				}
				if hashes.Contains(hash.SHA256) {
					f.Hashes.SHA256, _ = o.Hash(ctx, hash.SHA256)
				}
				f.Fresh = f.Hashes.Known()
			}
			if at, rel, ok := ParseTrashPath(p); ok {
				src.Trash = append(src.Trash, TrashFile{File: f, Rel: rel, TrashedAt: at})
				continue
			}
			if p == ".medialayer/repo.json" {
				src.HasRepo = true
				src.LibraryID = readLibraryID(ctx, o)
				continue
			}
			if Ignored(p) {
				continue
			}
			if sc.Inventory != nil {
				if inv, fresh, ok := sc.Inventory.Lookup(p, f.Size, f.ModTime); ok {
					f.Hashes = f.Hashes.Merge(inv.Hashes)
					f.Format, f.AudioHash, f.Decodes, f.Tags = inv.Format, inv.AudioHash, inv.Decodes, inv.Tags
					f.Fresh = f.Fresh || fresh
				}
			}
			src.Files = append(src.Files, f)
		}
		return nil
	})
	if err != nil {
		src.ListErr = err
		return src
	}
	src.Complete = true
	s.Settle.observe(sc.ID, src.Files, now)
	// A Trash file is settled: only MediaLayer writes there.
	for i := range src.Trash {
		src.Trash[i].Settled = true
	}
	if s.Prober != nil {
		// Trash files are read when the hash is not listed: they are few.
		for i := range src.Trash {
			tf := &src.Trash[i]
			if tf.Hashes.SHA256 == "" {
				if o, err := sc.Fs.NewObject(ctx, tf.Path); err == nil {
					if got, err := s.Prober.Probe(ctx, o); err == nil {
						tf.Hashes = tf.Hashes.Merge(got.Hashes)
						tf.Format, tf.AudioHash, tf.Decodes, tf.Fresh = got.Format, got.AudioHash, got.Decodes, true
					}
				}
			}
		}
	}
	return src
}

// readLibraryID reads the library id from repo.json.
func readLibraryID(ctx context.Context, o fs.Object) string {
	rc, err := o.Open(ctx)
	if err != nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	var r struct {
		LibraryID string `json:"library_id"`
	}
	if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&r); err != nil {
		return ""
	}
	return strings.TrimSpace(r.LibraryID)
}
