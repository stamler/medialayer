package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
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
	// Window, when not 0, replaces SettleTime; a negative one settles
	// every file at once (for tests of a caller).
	Window time.Duration `json:"-"`
}

func (st *Settle) window() time.Duration {
	if st.Window != 0 {
		return st.Window
	}
	return SettleTime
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
		f.Settled = now.Sub(s.Since) >= st.window()
	}
	st.Seen[src] = next
}

// wrote records a file MediaLayer itself put at p on src, so the next
// listing that shows it as written need not wait to see it unchanged: a
// file it wrote whole is Settled; one it moved from another path keeps
// the time that path was first seen as it is, if it is still that file
// (else it waits as a new one). A listing that shows another size or
// time starts its wait as for any file.
func (st *Settle) wrote(src, p string, size int64, mt time.Time, from string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := Seen{Size: size, MTime: mt} // Since zero: Settled
	if from != "" {
		old, ok := st.Seen[src][from]
		if !ok || old.Size != size || !old.MTime.Equal(mt) {
			return
		}
		s = old
	}
	if st.Seen == nil {
		st.Seen = map[string]map[string]Seen{}
	}
	if st.Seen[src] == nil {
		st.Seen[src] = map[string]Seen{}
	}
	st.Seen[src][p] = s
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
		if now.Sub(since) < st.window() {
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
	// LibraryID, when set, is the Library this folder is a copy of, as
	// the caller's own checks found (rule 2); the folder's repo.json is
	// not needed then, and the Sync never writes one.
	LibraryID string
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
	// MusicDir and ImportBatch are passed to the plan (Input).
	MusicDir    string
	ImportBatch int
	// Transfers is passed to Apply (Env) by Sync.
	Transfers int
	// ProbeBudget, when not 0, is how long one Sync may spend reading
	// files for their facts; the files left wait for the next Sync.
	ProbeBudget time.Duration
	// OutOfTime is set when a plan left files unread for ProbeBudget.
	OutOfTime bool
	planStart time.Time // when Plan began, for Decide's budget
	// Reading, if set, is told before each file is read for its facts:
	// how many of this round's files were read, and how many there are.
	// Once a listing's Trash files are read, it is told done == total.
	Reading func(done, total int, path string)
	// Probed, if set, is told each file read, so the caller can keep its
	// facts (an Inventory of its own) for later Syncs.
	Probed func(src string, f File)
	// BeforeWrite, if set, runs before a listing's leftovers are put
	// back (RecoverHeld); an error stops the Sync (the lock was lost).
	BeforeWrite func(ctx context.Context) error
	// Recovered, if set, is told how many held files went back on a
	// Source.
	Recovered func(src string, n int)
	// BeforeReads, if set, is asked once in each Decide, before any file
	// is read for its facts, with the files the plan needs facts of. It
	// may give facts for some of them, which are then not read (a file
	// the user says was moved keeps what was read at its old path), and
	// name files to leave unread in this Decide (ones it waits to ask
	// the user about): the plan waits on those, as on any file it lacks
	// facts of.
	BeforeReads func(in *Input, need []Action) (known []Known, hold []Loc)
}

// Known is what is known of a file without reading it.
type Known struct {
	Source string
	File   File // its Path names the file; its facts are filled in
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
	// One ProbeBudget for the Trash reads of the listings and the
	// plan's reads (Decide).
	s.OutOfTime, s.planStart = false, time.Now()
	in := Input{Writer: s.Writer, Device: s.Device, Now: now(), Catalog: s.Catalog,
		OutsideChanges: s.OutsideChanges, AcceptChanges: s.AcceptChanges, RestoreOld: s.RestoreOld,
		ContinueFewer: s.ContinueFewer, MusicDir: s.MusicDir, ImportBatch: s.ImportBatch}
	in.Primary = s.list(ctx, s.Primary, true, in.Now)
	if in.Primary.Online && in.Primary.Complete {
		in.Primary.Absent = s.Settle.absent(s.Primary.ID, s.Catalog, in.Primary.Files, in.Now)
	}
	for _, sc := range s.Secondaries {
		in.Secondaries = append(in.Secondaries, s.list(ctx, sc, false, in.Now))
	}
	if s.Writer {
		// Moves cut short (by a quit) left files in the hold folder: they
		// go where they were going, and that Source is listed again.
		if err := s.recoverHeld(ctx, &in); err != nil {
			return nil, in, err
		}
	}
	return s.Decide(ctx, in)
}

// recoverHeld puts back the held files of each Source that has some
// (RecoverHeld), and lists it again. Only a writable Source of this
// Library is written to; one where it fails is left out of this Sync,
// as one whose listing failed.
func (s *Syncer) recoverHeld(ctx context.Context, in *Input) error {
	for i, src := range append([]*Source{in.Primary}, in.Secondaries...) {
		sc := s.config(src.ID)
		if len(src.Held) == 0 || sc == nil || sc.Fs == nil || !src.Writable ||
			src.HasRepo && s.Catalog != nil && src.LibraryID != "" && src.LibraryID != s.Catalog.LibraryID {
			continue
		}
		if s.BeforeWrite != nil {
			if err := s.BeforeWrite(ctx); err != nil {
				return fmt.Errorf("%w: %w", ErrStopped, err)
			}
		}
		n, err := RecoverHeld(ctx, sc.Fs, src.Held, in.Now)
		if err != nil && ctx.Err() != nil {
			return fmt.Errorf("%w: %w", ErrStopped, err)
		}
		if err != nil {
			src.ListErr = fmt.Errorf("put back the files a move cut short left: %w", err)
			src.Complete = false
			continue
		}
		if n > 0 && s.Recovered != nil {
			s.Recovered(src.ID, n)
		}
		again := s.list(ctx, *sc, i == 0, in.Now)
		if i == 0 {
			if again.Online && again.Complete {
				again.Absent = s.Settle.absent(sc.ID, s.Catalog, again.Files, in.Now)
			}
			in.Primary = again
		} else {
			in.Secondaries[i-1] = again
		}
	}
	return nil
}

// Decide plans from listings that Plan made, reading the files that the
// plan needs facts of. A caller that changes the user's answers in in
// (AcceptChanges, ContinueFewer) decides again without listing again.
func (s *Syncer) Decide(ctx context.Context, in Input) (*Plan, Input, error) {
	start := s.planStart
	s.planStart = time.Time{}
	if start.IsZero() { // not from Plan: a fresh budget; OutOfTime stays Plan's
		start = time.Now()
	}
	var pl *Plan
	asked := s.BeforeReads == nil
	held := map[Loc]bool{}
	for round := 0; ; round++ {
		pl = MakePlan(in)
		need := pl.Of(OpNeedFacts)
		if !asked && len(need) > 0 {
			asked = true
			known, hold := s.BeforeReads(&in, need)
			for _, l := range hold {
				held[l] = true
			}
			filled := 0
			for _, k := range known {
				if s.fill(&in, k.Source, k.File.Path, k.File, false) {
					filled++
				}
			}
			if filled > 0 {
				round-- // planned again with them; not a round of reads
				continue
			}
		}
		if len(held) > 0 {
			kept := need[:0:0]
			for _, a := range need {
				if !held[Loc{a.Source, a.Path}] {
					kept = append(kept, a)
				}
			}
			need = kept
		}
		if len(need) == 0 || round == maxFactRounds {
			break
		}
		read, err := s.readAll(ctx, &in, need, start)
		if err != nil {
			return nil, in, err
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
	env := Env{Fs: map[string]fs.Fs{}, Prober: s.Prober, Now: s.Now, Transfers: s.Transfers, Settle: s.Settle}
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

// readAll reads the files a plan needs facts of, as many at once as
// rclone's --transfers (4 by default), and fills in their facts. It
// returns how many it read; it stops starting reads once ProbeBudget is
// spent.
func (s *Syncer) readAll(ctx context.Context, in *Input, need []Action, start time.Time) (int, error) {
	var (
		mu      sync.Mutex // in, read, started and the callbacks
		read    int
		started int
	)
	s.parallel(ctx, len(need), func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if started == len(need) || ctx.Err() != nil {
			return 0, false
		}
		if s.ProbeBudget > 0 && time.Since(start) > s.ProbeBudget {
			s.OutOfTime = true
			return 0, false
		}
		if s.Reading != nil {
			s.Reading(started, len(need), need[started].Path)
		}
		started++
		return started - 1, true
	}, func(i int) {
		a := need[i]
		mu.Lock()
		f := listed(in, a.Source, a.Path)
		var size int64
		var mt time.Time
		if f != nil {
			size, mt = f.Size, f.ModTime
		}
		mu.Unlock()
		if f == nil {
			return
		}
		got, ok := s.probe(ctx, a.Source, a.Path, size, mt)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if s.Probed != nil {
			s.Probed(a.Source, got)
		}
		if s.fill(in, a.Source, a.Path, got, true) {
			read++
		}
	})
	return read, ctx.Err()
}

// probe reads one file. ok is false when it can't be read.
//
// The facts are for the file as listed (size and modification time),
// which is how a later listing looks them up: on Proton Drive, opening a
// file changes the size and time its object reports.
func (s *Syncer) probe(ctx context.Context, src, p string, size int64, mt time.Time) (got File, ok bool) {
	sc := s.config(src)
	if sc == nil || sc.Fs == nil {
		return File{}, false
	}
	o, err := sc.Fs.NewObject(ctx, p)
	if err != nil {
		return File{}, false
	}
	got, err = s.Prober.Probe(ctx, o)
	if err != nil {
		if ctx.Err() == nil {
			fs.Errorf(o, "read: %v", err)
		}
		return File{}, false
	}
	got.Path, got.Size, got.ModTime = p, size, mt
	return got, true
}

// listed is a Source's file in the input, or nil.
func listed(in *Input, src, p string) *File {
	for _, sp := range append([]*Source{in.Primary}, in.Secondaries...) {
		if sp.ID != src {
			continue
		}
		for i := range sp.Files {
			if sp.Files[i].Path == p {
				return &sp.Files[i]
			}
		}
	}
	return nil
}

// fill gives a file of the input the facts read of it; fresh is false
// for facts known without reading it in this Sync. It returns false when
// the input has no such file.
func (s *Syncer) fill(in *Input, src, p string, got File, fresh bool) bool {
	set := func(f *File) {
		f.Hashes = f.Hashes.Merge(got.Hashes)
		if got.Hashes.SHA256 != "" {
			f.Hashes.SHA256 = got.Hashes.SHA256
		}
		f.Format, f.AudioHash, f.Decodes, f.Fresh = got.Format, got.AudioHash, got.Decodes, fresh
		if f.Decodes == Unknown {
			f.Decodes = No
		}
		if got.Tags != nil {
			f.Tags = got.Tags
		}
	}
	if f := listed(in, src, p); f != nil {
		set(f)
		return true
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
			if Held(p) && !PartialUpload(path.Base(p)) {
				// What a group of moves cut short left: the caller puts
				// it back (RecoverHeld) and lists again.
				src.Held = append(src.Held, p)
				continue
			}
			if strings.HasPrefix(p, tmpDir+"/") || Held(p) ||
				(!primary && sc.Fs.Features().PartialUploads && PartialUpload(path.Base(p))) {
				// What a copy cut short left: the caller removes it.
				src.Leftovers = append(src.Leftovers, p)
				continue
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
	if sc.LibraryID != "" {
		src.HasRepo, src.LibraryID = true, sc.LibraryID
	}
	s.Settle.observe(sc.ID, src.Files, now)
	// A Trash file is settled: only MediaLayer writes there.
	for i := range src.Trash {
		src.Trash[i].Settled = true
	}
	// Trash files are read when the hash is not listed or known, as many
	// at once as the files of a plan (readAll).
	var unread []int
	for i := range src.Trash {
		tf := &src.Trash[i]
		if tf.Hashes.SHA256 == "" && sc.Inventory != nil {
			if inv, _, ok := sc.Inventory.Lookup(tf.Path, tf.Size, tf.ModTime); ok && inv.Hashes.SHA256 != "" {
				tf.Hashes = tf.Hashes.Merge(inv.Hashes)
				tf.Format, tf.AudioHash, tf.Decodes, tf.Tags = inv.Format, inv.AudioHash, inv.Decodes, inv.Tags
			}
		}
		if tf.Hashes.SHA256 == "" && s.Prober != nil {
			unread = append(unread, i)
		}
	}
	var mu sync.Mutex // the Trash entries and the callbacks
	started := 0
	s.parallel(ctx, len(unread), func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if started == len(unread) || ctx.Err() != nil {
			return 0, false
		}
		if s.ProbeBudget > 0 && time.Since(s.planStart) > s.ProbeBudget/2 {
			// Half the budget at most, so Library files are read too;
			// the rest wait for the next Sync, unknown.
			s.OutOfTime = true
			return 0, false
		}
		i := unread[started]
		if s.Reading != nil {
			s.Reading(started, len(unread), src.Trash[i].Path)
		}
		started++
		return i, true
	}, func(i int) {
		mu.Lock()
		was := src.Trash[i].File
		mu.Unlock()
		got, ok := s.probe(ctx, sc.ID, was.Path, was.Size, was.ModTime)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		tf := &src.Trash[i]
		tf.Hashes = tf.Hashes.Merge(got.Hashes)
		tf.Format, tf.AudioHash, tf.Decodes, tf.Fresh = got.Format, got.AudioHash, got.Decodes, true
		if s.Probed != nil {
			s.Probed(sc.ID, got)
		}
	})
	if len(unread) > 0 && s.Reading != nil {
		s.Reading(len(unread), len(unread), "") // done: back to listing
	}
	return src
}

// parallel runs do on what next hands out, as many at once as rclone's
// --transfers (4 by default), until next has no more.
func (s *Syncer) parallel(ctx context.Context, n int, next func() (int, bool), do func(int)) {
	var wg sync.WaitGroup
	for range min(max(fs.GetConfig(ctx).Transfers, 1), n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i, ok := next()
				if !ok {
					return
				}
				do(i)
			}
		}()
	}
	wg.Wait()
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
