package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
)

// Prober reads a file and gives the facts MediaLayer needs: its File
// Hash (and SHA-1 and MD5), and for an Audio File its format, Audio
// Hash and whether it decodes. The core reads media files; the tests
// use fake ones.
type Prober interface {
	Probe(ctx context.Context, o fs.Object) (File, error)
}

// Env is where the executor works.
type Env struct {
	Fs     map[string]fs.Fs // each Source, by id
	Prober Prober
	Now    func() time.Time
	// Before, if set, runs before each action that changes a file; an
	// error stops Apply (the caller lost its sync lock, say).
	Before func(ctx context.Context, a Action) error
	// Done, if set, runs after each action that changed a file, for
	// progress: a group of moves reports each move as it is done.
	Done func(a Action)
	// Checked, if set, is told what each Check read of the file it
	// checked, so the caller can keep its facts: a later Sync need not
	// read it again, even one after a Sync cut short. It may be called
	// from several transfers at once.
	Checked func(source string, f File)
	// Transfers is how many copies, imports, restores and checks run at
	// once (each on its own file); 1 or less runs one at a time. Every
	// other action waits for those in flight, and runs alone.
	Transfers int
	// Settle, if set, records each file MediaLayer put at a path as
	// Settled (Settle.wrote): the next listing need not wait on it.
	Settle *Settle
	// Moved, if set, is told of each file MediaLayer moved: to a Trash,
	// or to a new path (rule 8's moves on a Secondary). from is the file
	// as it was, and to the file where it is now. The caller keeps what
	// it read of the file for it, so it is not read again there.
	Moved func(source string, from, to fs.Object)
}

// ErrStopped wraps an error from Env.Before: Apply stopped everything.
var ErrStopped = errors.New("stopped")

// Result is what Apply did.
type Result struct {
	Done []Action
	// Failed are the Secondaries whose actions stopped, and why.
	Failed map[string]error
	// CheckFailed are the file ids whose file on the Primary did not
	// read back as written.
	CheckFailed []string
}

// tmpDir is where a file is written before it gets its name, on the
// Source it is written to: a top-level .medialayer folder, which every
// listing ignores, so a copy that stops halfway is never a file at a
// New Path (Part 3, "Copy"). Only new copies go there: what is left in
// it is a copy cut short, and removed.
const tmpDir = ".medialayer/tmp"

// Apply does the actions of a plan, in order. An action on the Primary
// that fails stops everything, and the caller must not save the plan's
// Catalog: the next Sync decides again from the listings. An action on
// a Secondary that fails stops that Secondary only. Each file that the
// executor removes or replaces goes to the Trash of its Source first
// (rule 4), whatever the action.
func Apply(ctx context.Context, env Env, pl *Plan, primary string) (*Result, error) {
	if pl.Stopped {
		return nil, fmt.Errorf("the Sync stopped: %s", pl.Reason)
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	res := &Result{Failed: map[string]error{}}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	x := &executor{env: env, pl: pl, res: res, stamp: strings.ToLower(NewID()[16:])}
	par := newParallel(env.Transfers)
	// wait lets the transfers in flight end, and gives the first error
	// that stops everything.
	wait := func() error {
		par.wait()
		x.mu.Lock()
		defer x.mu.Unlock()
		return x.stop
	}
	// Moves on one Source are done as a group, so that two files can
	// swap their paths.
	var group []Action
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		g := group
		group = nil
		if err := wait(); err != nil {
			return err
		}
		if env.Before != nil {
			if err := env.Before(ctx, g[0]); err != nil {
				return fmt.Errorf("%w: %w", ErrStopped, err)
			}
		}
		if err := x.handle(ctx, x.moves(ctx, g), Action{Source: g[0].Source, Op: OpMove}, primary); err != nil {
			return err
		}
		return nil
	}
	for _, a := range pl.Actions {
		if len(group) > 0 && (a.Op != OpMove || group[0].Source != a.Source) {
			if err := flush(); err != nil {
				return res, err
			}
		}
		x.mu.Lock()
		failed, stop := res.Failed[a.Source] != nil, x.stop
		x.mu.Unlock()
		if stop != nil {
			break
		}
		if ctx.Err() != nil {
			group = nil // a group of moves cut short is not done in part
			break
		}
		if failed {
			continue
		}
		if a.Op == OpMove {
			group = append(group, a)
			continue
		}
		transfer := par.n > 1 && parallelOp(a.Op)
		if !transfer {
			if err := wait(); err != nil {
				return res, err
			}
		}
		if env.Before != nil && changesFiles(a.Op) {
			if err := env.Before(ctx, a); err != nil {
				cancel()
				_ = wait()
				return res, fmt.Errorf("%w: %w", ErrStopped, err)
			}
		}
		run := func(ctx context.Context) {
			x.mu.Lock()
			failed := res.Failed[a.Source] != nil || x.stop != nil || ctx.Err() != nil
			x.mu.Unlock()
			if failed {
				return // its Source failed while it waited its turn
			}
			err := x.do(ctx, a)
			if parallelOp(a.Op) {
				// A transfer cut short by the network is tried again: one
				// lost upload shouldn't end a sync of thousands.
				for _, d := range TransferRetries {
					if err == nil || ctx.Err() != nil {
						break
					}
					fs.Errorf(nil, "%s: %v; trying again in %s", a, err, d)
					select {
					case <-ctx.Done():
					case <-time.After(d):
					}
					if ctx.Err() == nil {
						err = x.do(ctx, a)
					}
				}
			}
			x.mu.Lock()
			defer x.mu.Unlock()
			if err := x.handle(ctx, err, a, primary); err != nil {
				if x.stop == nil {
					x.stop = err
					cancel() // the transfers in flight end too
				}
				return
			}
			if err == nil && env.Done != nil && changesFiles(a.Op) && res.Failed[a.Source] == nil {
				env.Done(a)
			}
		}
		if transfer {
			par.start(ctx, actionKeys(a), run)
		} else {
			run(ctx)
		}
	}
	if err := wait(); err != nil {
		return res, err
	}
	if err := flush(); err != nil {
		return res, err
	}
	if err := context.Cause(ctx); err != nil {
		// Stopped from outside, such as by a lost lock: the actions cut
		// short are not done, and no Source failed.
		return res, fmt.Errorf("%w: %w", ErrStopped, err)
	}
	return res, nil
}

// TransferRetries are the waits before each new try of a copy, import,
// restore or check that failed.
var TransferRetries = []time.Duration{5 * time.Second, 30 * time.Second}

// parallelOp reports an action that may run beside others, on its own
// file: a copy, an import, a restore or a check.
func parallelOp(op Op) bool {
	switch op {
	case OpCopy, OpImport, OpRestore, OpCheck:
		return true
	}
	return false
}

// actionKeys are what an action reads or writes: its Library file, and
// each path it touches on a Source. Two actions that share a key run in
// the plan's order.
func actionKeys(a Action) []string {
	var ks []string
	if a.FileID != "" {
		ks = append(ks, "f\x00"+a.FileID)
	}
	for _, l := range []Loc{{a.Source, a.Path}, {a.Source, a.To}, a.From} {
		if l.Path != "" {
			ks = append(ks, "p\x00"+l.Source+"\x00"+PrimaryKey(fold.String(l.Path)))
		}
	}
	return ks
}

// parallel runs up to n functions at once; one waits for those in
// flight that share a key with it. The wait is the function's own, so a
// check waiting on its upload doesn't hold back the next upload; up to
// 4n functions are started at a time, waiting or running.
type parallel struct {
	n       int
	slots   chan struct{} // running
	pending chan struct{} // started and not ended
	mu      sync.Mutex
	flying  []*flight
	wg      sync.WaitGroup
}

type flight struct {
	keys []string
	done chan struct{}
}

func newParallel(n int) *parallel {
	if n < 1 {
		n = 1
	}
	return &parallel{n: n, slots: make(chan struct{}, n), pending: make(chan struct{}, 4*n)}
}

func (p *parallel) start(ctx context.Context, keys []string, run func(context.Context)) {
	// Every function this one waits for started before it and holds a
	// pending place already, and the earliest has nothing to wait for,
	// so this never deadlocks.
	p.pending <- struct{}{}
	p.mu.Lock()
	var before []*flight
	live := p.flying[:0]
	for _, fl := range p.flying {
		select {
		case <-fl.done:
			continue // ended
		default:
		}
		live = append(live, fl)
		for _, k := range fl.keys {
			if containsKey(keys, k) {
				before = append(before, fl)
				break
			}
		}
	}
	p.flying = live
	me := &flight{keys: keys, done: make(chan struct{})}
	p.flying = append(p.flying, me)
	p.mu.Unlock()
	p.wg.Add(1)
	go func() {
		defer func() {
			close(me.done)
			<-p.pending
			p.wg.Done()
		}()
		for _, fl := range before {
			<-fl.done
		}
		p.slots <- struct{}{}
		defer func() { <-p.slots }()
		run(ctx)
	}()
}

func (p *parallel) wait() { p.wg.Wait() }

func containsKey(ks []string, k string) bool {
	for _, x := range ks {
		if x == k {
			return true
		}
	}
	return false
}

type executor struct {
	env   Env
	pl    *Plan
	res   *Result
	stamp string
	mu    sync.Mutex // n, res, stop: transfers run at once
	n     int
	stop  error // the error that stopped Apply
}

func (x *executor) handle(ctx context.Context, err error, a Action, primary string) error {
	if err == nil || ctx.Err() != nil {
		return nil // stopped as a whole (Apply's end says why), not this action
	}
	if a.Source == primary {
		return fmt.Errorf("%s: %w", a, err)
	}
	x.res.Failed[a.Source] = fmt.Errorf("%s: %w", a, err)
	return nil
}

func (x *executor) fsOf(id string) (fs.Fs, error) {
	f := x.env.Fs[id]
	if f == nil {
		return nil, fmt.Errorf("source %s is not open", id)
	}
	return f, nil
}

// testHookStep runs before each step that changes a file: a test that
// stops there, as a quit would, returns an error.
var testHookStep = func() error { return nil }

// holdName is a new name in the hold folder.
func (x *executor) holdName() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.n++
	return fmt.Sprintf("%s/%s-%d", HoldDir, x.stamp, x.n)
}

func (x *executor) tmpName() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.n++
	return fmt.Sprintf("%s/%s-%d", tmpDir, x.stamp, x.n)
}

func (x *executor) do(ctx context.Context, a Action) error {
	if changesFiles(a.Op) {
		if err := testHookStep(); err != nil {
			return err
		}
	}
	switch a.Op {
	case OpTrash:
		f, err := x.fsOf(a.Source)
		if err != nil {
			return err
		}
		if err := x.toTrash(ctx, f, a.Path); err != nil {
			return err
		}
	case OpCopy, OpImport, OpRestore:
		f, err := x.fsOf(a.Source)
		if err != nil {
			return err
		}
		sf, err := x.fsOf(a.From.Source)
		if err != nil {
			return err
		}
		src, err := sf.NewObject(ctx, a.From.Path)
		if err != nil {
			return fmt.Errorf("the copy at %s:%s: %w", a.From.Source, a.From.Path, err)
		}
		if a.Op == OpRestore && a.From.Source == a.Source && strings.HasPrefix(a.From.Path, ".medialayer/trash/") {
			// From the Primary's own Trash: a move. The hash is checked
			// before the move, so a wrong file stays in the Trash. It
			// moves straight to its path, never through a temporary
			// name: a quit between two moves would leave it at neither
			// place, and what is in the temporary folder is removed.
			if err := sameAs(ctx, src, a.Hashes); err != nil {
				return err
			}
			if f.Features().Move == nil {
				// No move on the server: a copy, through a temporary
				// name, so a quit never leaves part of one at its path.
				// The Trash keeps its file until it expires.
				o, err := x.place(ctx, f, a.To, a.Hashes, func(tmp string) error {
					_, err := operations.Copy(ctx, f, nil, tmp, src)
					return err
				})
				if err != nil {
					return err
				}
				x.wrote(ctx, a.Source, o, "")
				break
			}
			if err := x.toTrash(ctx, f, a.To); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
				return err
			}
			o, err := operations.Move(ctx, f, nil, a.To, src)
			if err != nil {
				return err
			}
			x.wrote(ctx, a.Source, o, "")
			break
		}
		o, err := x.place(ctx, f, a.To, a.Hashes, func(tmp string) error {
			_, err := operations.Copy(ctx, f, nil, tmp, src)
			return err
		})
		if err != nil {
			return err
		}
		x.wrote(ctx, a.Source, o, "")
	case OpCheck:
		f, err := x.fsOf(a.Source)
		if err != nil {
			return err
		}
		o, err := f.NewObject(ctx, a.Path)
		if err != nil {
			return err
		}
		// The time as listed: an opened Proton file reports another.
		listed := o.ModTime(ctx)
		got, err := x.env.Prober.Probe(ctx, o)
		if err != nil {
			return err
		}
		if x.env.Checked != nil {
			got.Path, got.Size, got.ModTime = o.Remote(), o.Size(), listed
			x.env.Checked(a.Source, got)
		}
		t := x.pl.Catalog.Tracks[a.FileID]
		if t == nil {
			break
		}
		if t.Hashes.Same(got.Hashes) {
			t.Verified = true
			t.Hashes = t.Hashes.Merge(got.Hashes)
		} else {
			x.mu.Lock()
			x.res.CheckFailed = append(x.res.CheckFailed, a.FileID)
			x.mu.Unlock()
		}
	case OpWriteRepo:
		f, err := x.fsOf(a.Source)
		if err != nil {
			return err
		}
		if _, err := f.NewObject(ctx, a.Path); err == nil {
			return fmt.Errorf("%s is there already", a.Path)
		}
		b, _ := json.Marshal(struct {
			LibraryID string `json:"library_id"`
		}{x.pl.Catalog.LibraryID})
		if _, err := operations.Rcat(ctx, f, a.Path, io.NopCloser(bytes.NewReader(b)), x.env.Now(), nil); err != nil {
			return err
		}
	case OpPurge:
		f, err := x.fsOf(a.Source)
		if err != nil {
			return err
		}
		o, err := f.NewObject(ctx, a.Path)
		if errors.Is(err, fs.ErrorObjectNotFound) {
			break
		}
		if err != nil {
			return err
		}
		if err := o.Remove(ctx); err != nil {
			return err
		}
	default:
		// Notes and Catalog changes: nothing to do on a file system.
		return nil
	}
	x.mu.Lock()
	x.res.Done = append(x.res.Done, a)
	x.mu.Unlock()
	return nil
}

// place writes a file at p through a temporary name: write fills the
// temporary name, which must have the hashes want; any file at p goes to
// the Trash first. It returns the file at p.
func (x *executor) place(ctx context.Context, f fs.Fs, p string, want Hashes, write func(tmp string) error) (fs.Object, error) {
	tmp := x.tmpName()
	if err := write(tmp); err != nil {
		return nil, err
	}
	o, err := f.NewObject(ctx, tmp)
	if err != nil {
		return nil, err
	}
	if err := sameAs(ctx, o, want); err != nil {
		_ = o.Remove(ctx) // never left at a Library Path
		return nil, err
	}
	if err := testHookStep(); err != nil {
		return nil, err
	}
	if err := x.toTrash(ctx, f, p); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
		return nil, err
	}
	if err := testHookStep(); err != nil {
		return nil, err
	}
	return operations.Move(ctx, f, nil, p, o)
}

// wrote records o, a file just put at its path on src (Settle.wrote);
// from is the path it was moved from, or "" for a file written whole.
func (x *executor) wrote(ctx context.Context, src string, o fs.Object, from string) {
	if x.env.Settle != nil && o != nil {
		x.env.Settle.wrote(src, o.Remote(), o.Size(), o.ModTime(ctx), from)
	}
}

// toTrash moves the file at p to the Trash of f.
func (x *executor) toTrash(ctx context.Context, f fs.Fs, p string) error {
	o, err := f.NewObject(ctx, p)
	if err != nil {
		return err
	}
	// Each file gets its own Trash folder, and nothing in a Trash is
	// ever written over: a path trashed twice in one Sync keeps both.
	for {
		x.mu.Lock()
		x.n++
		n := x.n
		x.mu.Unlock()
		dst := TrashPath(x.env.Now(), fmt.Sprintf("%s-%d", x.stamp, n), p)
		if _, err := f.NewObject(ctx, dst); err == nil {
			continue
		}
		moved, err := operations.Move(ctx, f, nil, dst, o)
		if err == nil {
			x.moved(ctx, f, o, moved, dst)
		}
		return err
	}
}

// moved tells Env.Moved of a file moved on f, from o to dst; to is
// what the move returned, if anything.
func (x *executor) moved(ctx context.Context, f fs.Fs, o, to fs.Object, dst string) {
	if x.env.Moved == nil {
		return
	}
	if to == nil {
		to, _ = f.NewObject(ctx, dst)
	}
	if to == nil {
		return
	}
	for id, sf := range x.env.Fs {
		if sf == f {
			x.env.Moved(id, o, to)
		}
	}
}

// moves does the moves of one Source. A move whose destination is the
// source of another move in the group (two files that swap paths, or a
// rename that only changes case) goes through a name in the hold folder;
// any other file at a destination goes to the Trash first.
//
// A file in the hold folder is at neither its old path nor its new one,
// so the group's journal (holdJournal) is written there first: if
// MediaLayer stops before the group is done, the next Sync finds the
// held files and puts each where it was going (RecoverHeld).
func (x *executor) moves(ctx context.Context, g []Action) error {
	f, err := x.fsOf(g[0].Source)
	if err != nil {
		return err
	}
	rules := PathRules{CaseInsensitive: f.Features().CaseInsensitive}
	from := map[string]bool{}
	for _, a := range g {
		from[rules.Key(a.Path)] = true
	}
	type pending struct {
		hold string
		a    Action
		orig fs.Object // the file before its move to the hold folder
	}
	var later []pending
	var journal []HeldMove
	for _, a := range g {
		if from[rules.Key(a.To)] {
			h := x.holdName()
			later = append(later, pending{hold: h, a: a})
			journal = append(journal, HeldMove{Hold: h, From: a.Path, To: a.To})
		}
	}
	var journalPath string
	if len(journal) > 0 {
		journalPath = x.holdName() + holdJournalExt
		b, err := json.Marshal(holdJournal{Moves: journal})
		if err != nil {
			return err
		}
		if _, err := operations.Rcat(ctx, f, journalPath, io.NopCloser(bytes.NewReader(b)), x.env.Now(), nil); err != nil {
			return fmt.Errorf("write %s: %w", journalPath, err)
		}
	}
	held := map[string]int{} // the move's index in later, by its From
	for i, pm := range later {
		held[pm.a.Path] = i
	}
	for _, a := range g {
		o, err := f.NewObject(ctx, a.Path)
		if err != nil {
			return err
		}
		if i, ok := held[a.Path]; ok {
			if err := testHookStep(); err != nil {
				return err
			}
			if _, err := operations.Move(ctx, f, nil, later[i].hold, o); err != nil {
				return err
			}
			later[i].orig = o
			continue
		}
		if err := x.toTrash(ctx, f, a.To); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
			return err
		}
		if err := testHookStep(); err != nil {
			return err
		}
		to, err := operations.Move(ctx, f, nil, a.To, o)
		if err != nil {
			return err
		}
		x.moved(ctx, f, o, to, a.To)
		x.wrote(ctx, g[0].Source, to, a.Path)
		x.res.Done = append(x.res.Done, a)
		x.progress(a)
	}
	for _, pm := range later {
		o, err := f.NewObject(ctx, pm.hold)
		if err != nil {
			return err
		}
		// What is at the destination now was not moved away: trash it.
		if err := x.toTrash(ctx, f, pm.a.To); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
			return err
		}
		if err := testHookStep(); err != nil {
			return err
		}
		to, err := operations.Move(ctx, f, nil, pm.a.To, o)
		if err != nil {
			return err
		}
		x.moved(ctx, f, pm.orig, to, pm.a.To)
		// Not marked (Settle.wrote): an earlier move here may have taken
		// its old path's entry. Swaps are rare; it waits as a new file.
		x.res.Done = append(x.res.Done, pm.a)
		x.progress(pm.a)
	}
	if journalPath != "" {
		// Every held file is in place: the journal goes. One left behind
		// names no held file, and the next Sync removes it.
		if o, err := f.NewObject(ctx, journalPath); err == nil {
			if err := o.Remove(ctx); err != nil {
				fs.Errorf(o, "remove the moves' journal: %v", err)
			}
		}
	}
	return nil
}

// progress tells the caller a move of a group is done (Env.Done), as it
// is: a group of thousands shouldn't show none done until the last.
func (x *executor) progress(a Action) {
	if x.env.Done != nil {
		x.env.Done(a)
	}
}

// sameAs checks that o has the hashes want, with the first hash type
// that both the file system and want have. Without one, the Check reads
// the file on the Primary, and the next Sync compares a Secondary's
// copy.
func sameAs(ctx context.Context, o fs.Object, want Hashes) error {
	types := o.Fs().Hashes()
	for _, c := range []struct {
		t    hash.Type
		want string
	}{{hash.SHA256, want.SHA256}, {hash.SHA1, want.SHA1}, {hash.MD5, want.MD5}} {
		if c.want == "" || !types.Contains(c.t) {
			continue
		}
		got, err := o.Hash(ctx, c.t)
		if err != nil || got == "" {
			continue
		}
		if !strings.EqualFold(got, c.want) {
			return fmt.Errorf("the copy at %s is not the file MediaLayer expected (%s %s, want %s)", o.Remote(), c.t, got, c.want)
		}
		return nil
	}
	return nil
}

// changesFiles reports the ops the executor does on a file system.
func changesFiles(op Op) bool {
	switch op {
	case OpTrash, OpMove, OpCopy, OpImport, OpRestore, OpPurge, OpWriteRepo:
		return true
	}
	return false
}
