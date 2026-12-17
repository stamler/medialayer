package library

import (
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

// TrashFile is a file in the Trash of a Source.
type TrashFile struct {
	File             // Path is its path on the Source: .medialayer/trash/<time>/<Rel>
	Rel       string `json:"rel"` // its Relative Path before MediaLayer moved it
	TrashedAt time.Time
}

// Source is one Source as one Sync sees it.
type Source struct {
	ID    string
	Rules PathRules
	// Online: MediaLayer found the Source (rule 2). Writable: this
	// Installation can write to it (R8).
	Online, Writable bool
	// ListErr is why the listing failed; Complete, that it reached the
	// end (rule 1).
	ListErr  error
	Complete bool
	// HasRepo and LibraryID are the Source's .medialayer (rule 1).
	HasRepo   bool
	LibraryID string
	// notThis is why the folder is not this Secondary (rule 2), set by
	// the planner.
	notThis string
	Files   []File
	// Leftovers are what a copy cut short left: files in the
	// executor's .medialayer/tmp, and on a Secondary the partial uploads
	// of rclone (name.<8 hex>.partial). No rule looks at them; the
	// caller removes them.
	Leftovers []string
	// Held are the files in the hold folder (HoldDir) and their
	// journals: moves cut short, which the caller puts back
	// (RecoverHeld) before it plans.
	Held  []string
	Trash []TrashFile
	// Absent are paths of the Catalog that the listings have not shown
	// to be gone for 2 minutes yet (rule 3 for a file that is gone).
	Absent map[string]bool
	// ClockOK: the clock of this device and of the storage service agree
	// within a day (Part 3, "Files that MediaLayer keeps in a Trash").
	ClockOK bool
	// ImportsOff: imports from this Secondary are off (Part 8, question 1).
	ImportsOff bool
	// FirstSync: this Secondary has not been Complete yet; there is no
	// import limit, and the user saw the counts before it started.
	FirstSync bool
	// ImportsToday counts the imports of the last 24 hours;
	// ImportsApproved, that the user let more go on today.
	ImportsToday    int
	ImportsApproved bool
	// Rank orders Sources by speed for a restore: lower is faster.
	Rank int
}

// Input is what one Sync knows.
type Input struct {
	Writer      bool   // rule 5: only a Writer syncs
	Device      string // the name of this device
	Now         time.Time
	Catalog     *Catalog
	Primary     *Source
	Secondaries []*Source // in repo.json order
	// OutsideChanges counts the files whose audio changed, or that became
	// damaged, outside MediaLayer in the last 24 hours, before this Sync.
	OutsideChanges int
	// The user's answer to a pause (Part 3, "When MediaLayer pauses").
	AcceptChanges, RestoreOld bool
	// ContinueFewer: the user selected "This is correct, continue".
	ContinueFewer bool
	// MusicDir, if set, is where a file new on a Secondary outside the
	// audio folder is imported (ImportPath).
	MusicDir string
	// ImportBatch, when not 0, is the most files rule 18 imports in one
	// Sync; the rest wait for the next (Plan.MoreImports), so a long
	// import is saved, and shown, a batch at a time.
	ImportBatch int
}

// Op is what an action does.
type Op string

const (
	OpStop           Op = "stop"            // rule 1: nothing is changed
	OpOffline        Op = "offline"         // rule 2
	OpUnreachable    Op = "unreachable"     // R8: not reachable from this device
	OpWait           Op = "wait"            // rule 3, or a step that waits for the Check
	OpNeedFacts      Op = "need-facts"      // a hash or decode MediaLayer must read first
	OpTrash          Op = "trash"           // move Path to the Trash of Source (rule 4)
	OpMove           Op = "move"            // move Path to To on Source
	OpCopy           Op = "copy"            // copy From to To on Source
	OpImport         Op = "import"          // copy From to To on the Primary, a new Library file
	OpRestore        Op = "restore"         // copy (or move, from its own Trash) From to To on the Primary
	OpAddTrack       Op = "add-track"       // rule 12: a new Library file
	OpUpdateTrack    Op = "update-track"    // rule 11: a new version
	OpMoveTrack      Op = "move-track"      // rule 8: a new Library Path
	OpMarkMissing    Op = "mark-missing"    // rule 9
	OpMarkDamaged    Op = "mark-damaged"    // rule 10
	OpTrackBack      Op = "track-back"      // a Missing Track's file is on the Primary again
	OpForget         Op = "forget-deletion" // an entry leaves the Deletions Log
	OpNotImported    Op = "not-imported"    // rule 18 (and 17): kept, shown to the user
	OpPossible       Op = "possible-restore"
	OpRelinkOffer    Op = "relink-offer" // a Missing Track and a file with its audio
	OpIncomplete     Op = "incomplete"   // a Library Path the Secondary can't hold, or names to fix
	OpPause          Op = "pause"        // too many outside changes
	OpPauseImports   Op = "pause-imports"
	OpPurge          Op = "purge" // delete a Trash file permanently
	OpCheck          Op = "check" // read back a file written to the Primary
	OpRemoveFromLib  Op = "remove-track"
	OpPrimaryRestore Op = "offer-restore-primary"
	OpWriteRepo      Op = "write-repo" // the first Sync of a Secondary marks it with the Library id
)

// Loc is a file on a Source.
type Loc struct {
	Source string `json:"source"`
	Path   string `json:"path"`
}

// Action is one step of a Sync, with the rule that chose it.
type Action struct {
	Rule   int    `json:"rule"`
	Op     Op     `json:"op"`
	Source string `json:"source,omitempty"`
	Path   string `json:"path,omitempty"`
	To     string `json:"to,omitempty"`
	From   Loc    `json:"from,omitzero"`
	FileID string `json:"file_id,omitempty"`
	Hashes Hashes `json:"hashes,omitzero"`
	Reason string `json:"reason,omitempty"`
}

func (a Action) String() string {
	s := fmt.Sprintf("rule %d %s %s:%s", a.Rule, a.Op, a.Source, a.Path)
	if a.To != "" {
		s += " -> " + a.To
	}
	if a.From.Path != "" {
		s += " from " + a.From.Source + ":" + a.From.Path
	}
	return s
}

// Source states (R22).
const (
	StateCopying     = "copying"
	StateSynced      = "synced"
	StatePaused      = "paused"
	StateOffline     = "offline"
	StateIncomplete  = "incomplete"
	StateUnreachable = "not reachable from this device"
)

// Plan is one Sync: its actions in the order to do them, and the
// Catalog after them.
type Plan struct {
	Stopped bool
	Reason  string
	Actions []Action
	Catalog *Catalog
	// States are each Source's state once the actions are done.
	States map[string]string
	// OutsideChanges are this Sync's outside audio changes and damage,
	// for the 24-hour count.
	OutsideChanges int
	// Imports are this Sync's imports, by Secondary.
	Imports map[string]int
	// Changed are the file ids whose version changed in this Sync.
	Changed map[string]bool
	// MoreImports: files wait to be imported in the next Sync
	// (Input.ImportBatch).
	MoreImports bool
}

// Of returns the actions with the op.
func (p *Plan) Of(op Op) []Action {
	var out []Action
	for _, a := range p.Actions {
		if a.Op == op {
			out = append(out, a)
		}
	}
	return out
}

// Limits (Part 8, questions 2 and 5; Part 3, "When MediaLayer pauses").
const (
	TrashDays    = 30
	ImportLimit  = 100
	PauseLimit   = 30
	SmallLibrary = 600
	FewerLimit   = 500
)

// fewerLimit is how many Library files may be gone from the Primary
// before rule 1 stops the Sync: 10% of the Library or 500, the smaller,
// and never fewer than 3 (a deviation from Part 8, question 2, which
// gives 0.5 for a Library of 5 files).
func fewerLimit(n int) int {
	return min(FewerLimit, max(3, int(math.Ceil(float64(n)/10))))
}

// pauseLimit is how many outside audio changes in 24 hours pause the
// Sync: 30, or 5% for a Library of fewer than 600 files, never fewer
// than 1.
func pauseLimit(n int) int {
	if n < SmallLibrary {
		return max(1, int(math.Ceil(float64(n)*5/100)))
	}
	return PauseLimit
}

// NewID is a new file id.
func NewID() string { return ulid.Make().String() }

// newID is a variable so that tests get stable ids.
var newID = NewID

type planner struct {
	in   Input
	cat  *Catalog // the Catalog as it becomes
	plan *Plan
	// Actions by phase: the Primary, each Secondary, then purges.
	primary []Action
	perSec  map[string]*secActions
	purges  []Action
	// sources are the files of each Source used as a copy source in
	// this plan, which no purge removes.
	used map[Loc]bool
	// primaryFiles are the Primary's files by key.
	primaryFiles map[string]*File
	primaryTaken map[string]bool // keys on the Primary, for imports
	// unread are the keys of the Primary's files not yet known (not
	// Settled, or no hash): a file imported earlier by a Sync that stopped
	// before it saved the Catalog looks like this, so no import goes
	// where one of them is until it is read.
	unread       map[string]bool
	batchImports int             // rule 18's imports in this plan (Input.ImportBatch)
	changed      map[string]bool // file ids changed in this Sync
	imported     map[string]Loc  // file id -> where its bytes are
	restoredFrom map[string]Loc
	restoredTo   map[Loc]string  // a Primary Trash file -> the path a restore moved it to
	locs         locs            // where the files of each listing are after the actions planned so far
	paused       map[string]bool // file ids whose change waits for the user
}

type secActions struct{ mark, trash, moves, copies, notes []Action }

// MakePlan plans one Sync.
func MakePlan(in Input) *Plan {
	p := &planner{in: in, cat: in.Catalog.Clone(), used: map[Loc]bool{}, perSec: map[string]*secActions{},
		changed: map[string]bool{}, imported: map[string]Loc{}, restoredFrom: map[string]Loc{},
		paused: map[string]bool{}, locs: newLocs(), restoredTo: map[Loc]string{}}
	p.plan = &Plan{Catalog: p.cat, States: map[string]string{}, Imports: map[string]int{}}
	if in.Now.IsZero() {
		p.in.Now = time.Now()
	}
	p.in.Secondaries = thisLibrary(in.Secondaries, in.Catalog.LibraryID)
	in.Secondaries = p.in.Secondaries
	// Rule 5: a Reader writes nothing.
	if !in.Writer {
		return p.stop(5, "this Installation is a Reader: it cannot write to the Primary")
	}
	// Rule 1, the parts that need no comparison.
	pr := in.Primary
	switch {
	case pr == nil || !pr.Online || pr.ListErr != nil:
		why := "MediaLayer cannot list the Primary"
		if pr != nil && pr.ListErr != nil {
			why += ": " + pr.ListErr.Error()
		}
		return p.stop(1, why)
	case !pr.Complete:
		return p.stop(1, "the listing of the Primary stopped before the end")
	case !pr.HasRepo:
		return p.stop(1, "the Primary has no .medialayer folder")
	case pr.LibraryID != in.Catalog.LibraryID:
		return p.stop(1, fmt.Sprintf("the .medialayer folder of the Primary is of a different Library (%s)", pr.LibraryID))
	}
	gone := p.primaryPhase()
	// Rule 1, far fewer files: the Library files that rule 9 would find
	// gone, against the Library files that are not Missing Tracks.
	present := 0
	for _, t := range in.Catalog.Tracks {
		if t.State != Missing {
			present++
		}
	}
	if gone > 0 && !in.ContinueFewer && gone >= fewerLimit(present) {
		p2 := &planner{in: in, cat: in.Catalog.Clone()}
		p2.plan = &Plan{Catalog: p2.cat, States: map[string]string{}}
		pl := p2.stop(1, fmt.Sprintf("the Primary has far fewer files than the Library: %d of %d are gone", gone, present))
		pl.Actions = append(pl.Actions, Action{Rule: 1, Op: OpPrimaryRestore, Source: pr.ID,
			Reason: "offer \"Restore the Library to the Primary\" from each Complete Secondary, and \"This is correct, continue\""})
		return pl
	}
	for _, s := range in.Secondaries {
		p.secondary(s)
	}
	// No purge while a Library file on the Primary is not decided yet (a
	// file gone for less than 2 minutes, or one MediaLayer must read
	// first): a Trash copy may be the only copy it will need.
	undecided := false
	for _, a := range p.primary {
		if undecidedAct(a, pr.ID) {
			undecided = true
		}
	}
	for _, s := range p.allSources() {
		if !undecided {
			p.purgeTrash(s)
		}
	}
	// The order of the actions: the Primary first, then each Secondary
	// (trash, moves, copies, notes), then purges.
	acts := p.primary
	for _, s := range in.Secondaries {
		if sa := p.perSec[s.ID]; sa != nil {
			acts = append(acts, sa.mark...)
			acts = append(acts, sa.trash...)
			acts = append(acts, sa.moves...)
			acts = append(acts, sa.copies...)
			acts = append(acts, sa.notes...)
		}
	}
	acts = append(acts, p.purges...)
	p.plan.Actions = acts
	p.plan.Changed = p.changed
	if _, ok := p.plan.States[pr.ID]; !ok {
		p.plan.States[pr.ID] = StateSynced
	}
	return p.plan
}

func (p *planner) stop(rule int, why string) *Plan {
	p.plan.Stopped, p.plan.Reason = true, why
	p.plan.Actions = []Action{{Rule: rule, Op: OpStop, Reason: why}}
	p.plan.Catalog = p.in.Catalog.Clone()
	return p.plan
}

func (p *planner) allSources() []*Source {
	return append([]*Source{p.in.Primary}, p.in.Secondaries...)
}

func (p *planner) add(a Action) { p.primary = append(p.primary, a) }

// ---- The Primary: rules 7 to 12 ----

// primaryPhase applies rules 7 to 12 to the Catalog, and returns how many
// Library files rule 9 found gone.
func (p *planner) primaryPhase() int {
	pr := p.in.Primary
	p.primaryFiles = map[string]*File{}
	p.primaryTaken = map[string]bool{}
	p.unread = map[string]bool{}
	unsettled := false
	for i := range pr.Files {
		f := &pr.Files[i]
		if Ignored(f.Path) {
			continue
		}
		p.primaryTaken[pr.Rules.Key(f.Path)] = true
		if prev, ok := p.primaryFiles[PrimaryKey(f.Path)]; ok && prev.Path == PrimaryKey(f.Path) {
			continue // two names, one NFC form: the one in NFC wins
		}
		p.primaryFiles[PrimaryKey(f.Path)] = f
		if !f.Settled {
			unsettled = true
		}
	}
	tracks := p.cat.Sorted()
	claimed := map[string]bool{} // primary keys that are a track's file
	var goneTracks []*Track
	var damaged, changedAudio []*Track
	changedFile := map[string]*File{}
	for _, t := range tracks {
		k := PrimaryKey(t.Path)
		f := p.primaryFiles[k]
		if f == nil {
			if t.State == Missing {
				goneTracks = append(goneTracks, t) // still missing: rule 8 may find it moved
			} else if pr.Absent[t.Path] {
				p.add(Action{Rule: 3, Op: OpWait, Source: pr.ID, Path: t.Path, FileID: t.FileID,
					Reason: "gone from the Primary for less than 2 minutes"})
				claimed[k] = true
			} else {
				goneTracks = append(goneTracks, t)
			}
			continue
		}
		if t.State == Missing {
			// A Missing Track's path holds a file again: its own (a
			// person put it back), or a new file that rule 12 adds.
			if f.Settled && t.Has(f.Hashes) {
				claimed[k] = true
				t.State = Present
				t.Verified = true
				if !t.IsCurrent(f.Hashes) {
					t.setVersion(f.version())
					p.changed[t.FileID] = true
				}
				p.add(Action{Rule: 9, Op: OpTrackBack, Source: pr.ID, Path: t.Path, FileID: t.FileID,
					Reason: "the file of the Missing Track is on the Primary again"})
			} else {
				goneTracks = append(goneTracks, t)
			}
			continue
		}
		claimed[k] = true
		if !f.Settled {
			p.add(Action{Rule: 3, Op: OpWait, Source: pr.ID, Path: f.Path, FileID: t.FileID, Reason: "not Settled"})
			continue
		}
		if !t.Hashes.Known() && f.Hashes.Known() {
			// A Library file that MediaLayer has not read yet (a Catalog
			// made from an index, which has no File Hashes): its file on
			// the Primary is its first known version.
			t.setVersion(f.version())
			if t.Format == "" {
				t.Format = f.Format
			}
			if t.Tags == nil && f.Tags != nil {
				t.Tags = cloneMap(f.Tags)
			}
			t.Size = f.Size
			continue
		}
		same, known := t.Hashes.Compare(f.Hashes)
		if !known || (!same && f.Hashes.SHA256 == "" && t.Hashes.SHA256 != "") {
			p.add(Action{Rule: 3, Op: OpNeedFacts, Source: pr.ID, Path: f.Path, FileID: t.FileID, Reason: "hash"})
			continue
		}
		if same {
			t.Hashes = t.Hashes.Merge(f.Hashes)
			if t.AudioHash == "" && f.AudioHash != "" {
				// The same file, read for the first time (a Catalog made
				// from an index that had no Audio Hash yet): a later retag
				// is then not counted as an outside change (rule 11).
				t.AudioHash, t.Hashes.Audio = f.AudioHash, f.AudioHash
				if t.Format == "" {
					t.Format = f.Format
				}
			}
			if !t.Verified && f.Fresh && f.Hashes.SHA256 != "" && f.Hashes.SHA256 == t.Hashes.SHA256 {
				t.Verified = true // the Check of an earlier Sync did not run
			}
			continue
		}
		if !t.Verified {
			// MediaLayer wrote this file (an import or a restore), and it is
			// not the file MediaLayer copied: the copy failed the Check. The
			// file is never a new version of the track (rule 11); it is
			// written again.
			if loc, h, ok := p.copyOf(t, true); ok {
				p.replaceOnPrimary(t, f, loc, h, 9, "the copy on the Primary did not pass the Check")
			} else if t.State != Damaged {
				t.State = Damaged
				p.add(Action{Rule: 10, Op: OpMarkDamaged, Source: pr.ID, Path: t.Path, FileID: t.FileID,
					Reason: "the copy on the Primary did not pass the Check, and no Source has the file"})
			}
			continue
		}
		// The file changed. Damage (rule 10) before a change (rule 11).
		if Lossless(t.Format) && f.Decodes == Unknown {
			p.add(Action{Rule: 10, Op: OpNeedFacts, Source: pr.ID, Path: f.Path, FileID: t.FileID, Reason: "decode"})
			continue
		}
		if Lossless(t.Format) && f.Decodes == No {
			damaged = append(damaged, t)
			changedFile[t.FileID] = f
			continue
		}
		isAudio := AudioName(t.Path) && t.Format != ""
		if isAudio && f.AudioHash == "" && f.Decodes != No {
			p.add(Action{Rule: 11, Op: OpNeedFacts, Source: pr.ID, Path: f.Path, FileID: t.FileID, Reason: "audio hash"})
			continue
		}
		if isAudio && (f.AudioHash == "" || f.AudioHash != t.AudioHash) {
			changedAudio = append(changedAudio, t)
			changedFile[t.FileID] = f
			continue
		}
		p.updateTrack(t, f, "the file changed on the Primary (a retag)")
	}

	// The other files on the Primary: settled, not a track's file.
	var newFiles []*File
	for k, f := range p.primaryFiles {
		if claimed[k] {
			continue
		}
		if !f.Settled {
			p.unread[pr.Rules.Key(f.Path)] = true
			p.add(Action{Rule: 3, Op: OpWait, Source: pr.ID, Path: f.Path, Reason: "not Settled"})
			continue
		}
		if !f.Hashes.Known() {
			p.unread[pr.Rules.Key(f.Path)] = true
			p.add(Action{Rule: 3, Op: OpNeedFacts, Source: pr.ID, Path: f.Path, Reason: "hash"})
			unsettled = true // a move may wait on it
			continue
		}
		newFiles = append(newFiles, f)
	}
	sort.Slice(newFiles, func(i, j int) bool { return newFiles[i].Path < newFiles[j].Path })

	// Rule 7 is about Secondaries (see secondary); on the Primary a
	// Deleted File put back by a person is handled with rule 12 below.

	// Rule 8: moves. First by the File Hash the Catalog has, then a move
	// with a retag: exactly one gone file and one new file with an Audio
	// Hash.
	paired := map[*File]bool{}
	var stillGone []*Track
	for _, t := range goneTracks {
		var hit *File
		for _, f := range newFiles {
			if !paired[f] && t.IsCurrent(f.Hashes) {
				hit = f
				break
			}
		}
		if hit == nil {
			stillGone = append(stillGone, t)
			continue
		}
		paired[hit] = true
		p.moveTrack(t, hit, false)
	}
	needAudio := false
	goneByAudio := map[string][]*Track{}
	for _, t := range stillGone {
		if t.AudioHash != "" {
			goneByAudio[t.AudioHash] = append(goneByAudio[t.AudioHash], t)
		}
	}
	newByAudio := map[string][]*File{}
	for _, f := range newFiles {
		if paired[f] || !AudioName(f.Path) {
			continue
		}
		if f.AudioHash == "" && f.Decodes != No && len(goneByAudio) > 0 {
			p.add(Action{Rule: 8, Op: OpNeedFacts, Source: pr.ID, Path: f.Path, Reason: "audio hash"})
			needAudio = true
			continue
		}
		if f.AudioHash != "" {
			newByAudio[f.AudioHash] = append(newByAudio[f.AudioHash], f)
		}
	}
	var gone []*Track
	for _, t := range stillGone {
		g := goneByAudio[t.AudioHash]
		n := newByAudio[t.AudioHash]
		if t.AudioHash != "" && len(g) == 1 && len(n) == 1 {
			paired[n[0]] = true
			p.moveTrack(t, n[0], true)
			continue
		}
		gone = append(gone, t)
	}

	// Rule 9: gone from the Primary. While any file on the Primary is
	// not Settled, or lacks the facts that would show a move, a gone
	// file waits: it may be that file, moved.
	newlyGone := 0
	for _, t := range gone {
		if t.State != Missing {
			newlyGone++
		}
	}
	for _, t := range gone {
		if (unsettled || needAudio) && t.State != Missing {
			p.add(Action{Rule: 3, Op: OpWait, Source: pr.ID, Path: t.Path, FileID: t.FileID,
				Reason: "gone, but a file on the Primary is not Settled or not read yet: it may be a move"})
			continue
		}
		p.restoreGone(t)
	}

	// Rules 10 and 11, with the pause for many outside changes.
	n := len(p.in.Catalog.Tracks)
	count := len(damaged) + len(changedAudio)
	over := count > 0 && p.in.OutsideChanges+count > pauseLimit(n)
	pause := over && !p.in.AcceptChanges && !p.in.RestoreOld
	for _, t := range damaged {
		f := changedFile[t.FileID]
		if pause {
			p.pauseTrack(t, f, 10)
			continue
		}
		p.repairDamaged(t, f)
	}
	for _, t := range changedAudio {
		f := changedFile[t.FileID]
		switch {
		case pause:
			p.pauseTrack(t, f, 11)
		case over && p.in.RestoreOld:
			p.restoreOld(t, f)
		default:
			p.updateTrack(t, f, "the audio changed on the Primary, outside MediaLayer")
		}
	}
	if pause {
		p.plan.States[pr.ID] = StatePaused
	}
	p.plan.OutsideChanges = count

	// Rule 12: each other file on the Primary is a new Library file. A
	// file with a File Hash from an entry of the Deletions Log is that
	// deleted track, put back by a person: it takes the entry's file id
	// and File History, and the entry leaves the Log (a deviation:
	// Part 3 gives it a new file id, which would let a copy of another
	// version of it on a Secondary be imported again as a new track).
	for _, f := range newFiles {
		if paired[f] {
			continue
		}
		if d := p.deletionOf(f.Hashes); d != nil {
			t := &Track{FileID: d.FileID, Path: f.Path, Size: f.Size, Format: d.Format, AudioHash: d.AudioHash,
				Tags: cloneMap(d.Tags), Art: append([]string(nil), d.Art...), Verified: true, AddedAt: p.in.Now}
			for _, h := range d.History {
				t.setVersion(h)
			}
			t.setVersion(f.version())
			if f.Format != "" {
				t.Format = f.Format
			}
			p.cat.Tracks[t.FileID] = t
			p.cat.removeDeletion(d.ID)
			p.add(Action{Rule: 12, Op: OpForget, Source: p.in.Primary.ID, Path: f.Path, FileID: t.FileID,
				Reason: fmt.Sprintf("a person put the deleted file %s on the Primary again", d.Path)})
			p.changed[t.FileID] = true
			continue
		}
		t := &Track{FileID: newID(), Path: f.Path, Size: f.Size, Hashes: f.version(), Format: f.Format,
			AudioHash: f.AudioHash, Tags: cloneMap(f.Tags), Verified: true, AddedAt: p.in.Now}
		p.cat.Tracks[t.FileID] = t
		p.changed[t.FileID] = true
		p.add(Action{Rule: 12, Op: OpAddTrack, Source: p.in.Primary.ID, Path: f.Path, FileID: t.FileID, Hashes: t.Hashes})
	}
	return newlyGone
}

func (p *planner) deletionOf(h Hashes) *Deletion {
	for _, d := range p.cat.Deletions {
		if d.Has(h) {
			return d
		}
	}
	return nil
}

func (p *planner) moveTrack(t *Track, f *File, retag bool) {
	from := t.Path
	t.Path = f.Path
	t.State = Present
	t.Verified = true
	reason := "the file has a new path on the Primary"
	if retag {
		reason = "the file has a new path and new tags on the Primary (one gone file and one new file with its audio)"
	}
	if !t.IsCurrent(f.Hashes) {
		t.setVersion(f.version())
		p.changed[t.FileID] = true
	} else {
		t.Hashes = t.Hashes.Merge(f.Hashes)
	}
	if f.Tags != nil {
		t.Tags = cloneMap(f.Tags)
	}
	p.add(Action{Rule: 8, Op: OpMoveTrack, Source: p.in.Primary.ID, Path: from, To: f.Path, FileID: t.FileID,
		Reason: reason})
}

func (p *planner) updateTrack(t *Track, f *File, why string) {
	t.setVersion(f.version())
	t.AudioHash = f.AudioHash
	t.Size = f.Size
	if f.Format != "" {
		t.Format = f.Format
	}
	if f.Tags != nil {
		t.Tags = cloneMap(f.Tags)
	}
	t.Verified = true
	p.changed[t.FileID] = true
	p.add(Action{Rule: 11, Op: OpUpdateTrack, Source: p.in.Primary.ID, Path: t.Path, FileID: t.FileID,
		Hashes: t.Hashes, Reason: why})
}

func (p *planner) pauseTrack(t *Track, f *File, rule int) {
	p.paused[t.FileID] = true
	p.add(Action{Rule: rule, Op: OpPause, Source: p.in.Primary.ID, Path: t.Path, FileID: t.FileID,
		Hashes: f.Hashes, Reason: "too many files changed outside MediaLayer in 24 hours: \"Accept the changes\" or \"Restore the old files\""})
}

// copyOf finds a copy of one version of t: on a Secondary (any path,
// Settled) or in a Trash. It takes the current version from any Source
// before an older one, then the fastest Source. good asks that the copy
// is not known to be damaged.
func (p *planner) copyOf(t *Track, good bool) (Loc, Hashes, bool) {
	type cand struct {
		loc   Loc
		h     Hashes
		age   int // 0 is the current version
		rank  int
		trash bool
	}
	var cs []cand
	versions := t.Versions()
	consider := func(s *Source, f *File, trash bool) {
		if !f.Settled {
			return
		}
		for i, v := range versions {
			if v.Same(f.Hashes) {
				if good && i > 0 && f.Decodes == No {
					return // an older version that does not decode is no repair
				}
				// The current version is the track's own bytes: a copy of
				// it is right even when it does not decode.
				if good && i > 0 && f.Decodes != Yes && Lossless(t.Format) {
					return // an older version must be known to decode
				}
				cs = append(cs, cand{Loc{s.ID, f.Path}, f.Hashes.Merge(v), i, s.Rank, trash})
				return
			}
		}
	}
	for _, s := range p.in.Secondaries {
		if !s.Online {
			continue
		}
		for i := range s.Files {
			if !Ignored(s.Files[i].Path) {
				consider(s, &s.Files[i], false)
			}
		}
	}
	for _, s := range p.allSources() {
		if s == nil || !s.Online {
			continue
		}
		for i := range s.Trash {
			consider(s, &s.Trash[i].File, true)
		}
	}
	if len(cs) == 0 {
		return Loc{}, Hashes{}, false
	}
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.age != b.age {
			return a.age < b.age
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.trash != b.trash {
			return !a.trash
		}
		if a.loc.Source != b.loc.Source {
			return a.loc.Source < b.loc.Source
		}
		return a.loc.Path < b.loc.Path
	})
	return cs[0].loc, cs[0].h, true
}

// restoreGone applies rule 9 (and 14) to a track that is gone from the
// Primary.
func (p *planner) restoreGone(t *Track) {
	if f := p.primaryFiles[PrimaryKey(t.Path)]; f != nil && !f.Settled {
		// A file is being written at the Missing Track's path: it may be
		// the track's own file, put back (rule 3).
		p.add(Action{Rule: 3, Op: OpWait, Source: p.in.Primary.ID, Path: t.Path, FileID: t.FileID,
			Reason: "a file that is not Settled is at the path of this Missing Track"})
		return
	}
	loc, h, ok := p.copyOf(t, true)
	if !ok {
		if t.State != Missing {
			t.State = Missing
			p.add(Action{Rule: 9, Op: OpMarkMissing, Source: p.in.Primary.ID, Path: t.Path, FileID: t.FileID,
				Reason: "gone from the Primary, and no Secondary and no Trash has a copy that MediaLayer can use (a lossless copy must decode)"})
		}
		for _, u := range p.cat.Sorted() {
			if u != t && u.State != Missing && t.AudioHash != "" && u.AudioHash == t.AudioHash {
				p.add(Action{Rule: 9, Op: OpRelinkOffer, Source: p.in.Primary.ID, Path: t.Path, To: u.Path,
					FileID: t.FileID, Reason: "another Library file has the audio of this Missing Track"})
				break
			}
		}
		return
	}
	rule := 9
	if t.State == Missing && p.atPathOf(loc, t.Path) {
		rule = 14
	}
	// Never over a file on the Primary: a file there (Settled or not) is
	// a person's new file, which rule 12 adds, so the restored file takes
	// a free path next to it.
	key := p.in.Primary.Rules.Key
	taken := func(k string) bool {
		if p.primaryTaken[k] {
			return true
		}
		for _, u := range p.cat.Tracks {
			if u != t && u.State != Missing && key(u.Path) == k {
				return true
			}
		}
		return false
	}
	to := FreePath(t.Path, taken, key)
	p.primaryTaken[key(to)] = true
	older := !t.IsCurrent(h)
	if older {
		t.setVersion(h)
	}
	t.Path = to
	t.State = Present
	t.Verified = false
	from := p.restoreSource(loc, to)
	p.used[loc] = true
	p.restoredFrom[t.FileID] = from
	p.changed[t.FileID] = true
	reason := "gone from the Primary"
	if older {
		reason += "; the copy is an older version"
	}
	p.add(Action{Rule: rule, Op: OpRestore, Source: p.in.Primary.ID, Path: to, To: to, From: from, FileID: t.FileID,
		Hashes: h, Reason: reason})
	p.add(Action{Rule: rule, Op: OpCheck, Source: p.in.Primary.ID, Path: to, FileID: t.FileID, Hashes: h})
}

func (p *planner) atPathOf(l Loc, libPath string) bool {
	for _, s := range p.in.Secondaries {
		if s.ID == l.Source {
			return s.Rules.Key(l.Path) == s.Rules.Key(libPath)
		}
	}
	return false
}

func (p *planner) takenOnPrimary(key string) bool { return p.primaryTaken[key] }

// repairDamaged applies rule 10: replace the damaged file from a good
// copy, or keep it and mark the track damaged. The Catalog keeps the
// good version, so no Secondary gets the damage.
func (p *planner) repairDamaged(t *Track, f *File) {
	loc, h, ok := p.copyOf(t, true)
	if !ok {
		if t.State != Damaged {
			t.State = Damaged
			p.add(Action{Rule: 10, Op: OpMarkDamaged, Source: p.in.Primary.ID, Path: t.Path, FileID: t.FileID,
				Reason: "the file on the Primary does not decode, and no Secondary or Trash has a good copy"})
		}
		return
	}
	p.replaceOnPrimary(t, f, loc, h, 10, "the file on the Primary is damaged")
}

// restoreOld is "Restore the old files" for a file whose audio changed.
func (p *planner) restoreOld(t *Track, f *File) {
	loc, h, ok := p.copyOf(t, true)
	if !ok {
		p.updateTrack(t, f, "the user selected \"Restore the old files\", but no Source has the old file")
		return
	}
	p.replaceOnPrimary(t, f, loc, h, 11, "the user selected \"Restore the old files\"")
}

// restoreSource is where a restore to the Primary at to copies from: a
// file in the Primary's own Trash is moved by the first restore that
// uses it; each later one copies it from where the first put it.
func (p *planner) restoreSource(loc Loc, to string) Loc {
	if at, ok := p.restoredTo[loc]; ok {
		return Loc{p.in.Primary.ID, at}
	}
	if loc.Source == p.in.Primary.ID {
		p.restoredTo[loc] = to
	}
	return loc
}

func (p *planner) replaceOnPrimary(t *Track, f *File, loc Loc, h Hashes, rule int, why string) {
	if !t.IsCurrent(h) {
		t.setVersion(h)
		why += "; the copy is an older version"
	}
	t.State = Present
	t.Verified = false
	from := p.restoreSource(loc, t.Path)
	p.used[loc] = true
	p.restoredFrom[t.FileID] = from
	p.add(Action{Rule: rule, Op: OpTrash, Source: p.in.Primary.ID, Path: f.Path, FileID: t.FileID, Reason: why})
	p.add(Action{Rule: rule, Op: OpRestore, Source: p.in.Primary.ID, Path: t.Path, To: t.Path, From: from,
		FileID: t.FileID, Hashes: h, Reason: why})
	p.add(Action{Rule: rule, Op: OpCheck, Source: p.in.Primary.ID, Path: t.Path, FileID: t.FileID, Hashes: h})
}

// ---- A Secondary: rules 13 to 18 ----

func (p *planner) sa(s *Source) *secActions {
	if p.perSec[s.ID] == nil {
		p.perSec[s.ID] = &secActions{}
	}
	return p.perSec[s.ID]
}

func (p *planner) secondary(s *Source) {
	if s.notThis != "" {
		p.plan.States[s.ID] = StateOffline
		p.sa(s).notes = append(p.sa(s).notes, Action{Rule: 2, Op: OpOffline, Source: s.ID, Reason: s.notThis})
		return
	}
	if !s.Online {
		p.plan.States[s.ID] = StateOffline
		p.sa(s).notes = append(p.sa(s).notes, Action{Rule: 2, Op: OpOffline, Source: s.ID,
			Reason: "MediaLayer cannot find this Secondary"})
		return
	}
	if !s.Writable {
		p.plan.States[s.ID] = StateUnreachable
		p.sa(s).notes = append(p.sa(s).notes, Action{Rule: 5, Op: OpUnreachable, Source: s.ID,
			Reason: "this device cannot write to this Secondary; another Writer syncs it (R8)"})
		return
	}
	if s.ListErr != nil || !s.Complete {
		why := "the listing of this Secondary did not complete"
		if s.ListErr != nil {
			why += ": " + s.ListErr.Error()
		}
		p.plan.States[s.ID] = StateOffline
		p.sa(s).notes = append(p.sa(s).notes, Action{Rule: 2, Op: OpOffline, Source: s.ID, Reason: why})
		return
	}
	// Rule 2: the folder must be this Secondary. A folder with the
	// .medialayer of another Library, or with none after the first Sync
	// (an empty mount point, another disk with the same name), is not.
	if !s.HasRepo {
		p.sa(s).mark = append(p.sa(s).mark, Action{Rule: 2, Op: OpWriteRepo, Source: s.ID,
			Path: ".medialayer/repo.json", Reason: "the first Sync of this Secondary"})
	}
	sp := &secPass{p: p, s: s, sa: p.sa(s)}
	sp.run()
}

// secPass is one Secondary's pass.
type secPass struct {
	p  *planner
	s  *Source
	sa *secActions

	lib        map[string]*Track // Library Paths by the Secondary's key
	missingAt  map[string]*Track
	unholdable map[string]bool
	at         map[string][]*File
	atLib      map[*File]*Track
	handled    map[*File]bool
	satisfied  map[string]*File // file id -> the file that is (or becomes) its copy at its Library Path
	filled     map[string]bool  // file id -> a copy is planned
	kept       map[string]bool  // keys where a file stays: nothing may arrive there
	arrivals   []arrival
	incomplete bool
	waiting    bool
	imports    int
	libAudio   map[string]bool
	delAudio   map[string]bool
	importStop bool
	unreadWait map[string]bool  // albums here (by key) that wait for unread files on the Primary
	copyOf     map[*File]*Track // copies that rule 15 trashes, and the Library file

	byHash    map[string][]*Track // withHashes
	audioDirs map[string]bool     // companionHome
	audioIn   map[string]bool     // companionHome
	libIn     map[string]bool     // companionHome: folders with Library audio inside, by the Primary's key
	libDirs   map[string]bool     // companionHome: folders with Library audio right in them, by the Primary's key
	libNested map[string]bool     // companionHome: folders with Library audio in a folder below them, by the Primary's key
	libSuffix map[string]bool     // companionHome: album folders (by key) the Library has also with a suffix, "X (ALAC)"
	noHome    map[string]bool     // albums here (by key) of companions only, whose tracks are in several folders
}

type arrival struct {
	key string
	act Action
}

func (sp *secPass) note(a Action) { sp.sa.notes = append(sp.sa.notes, a) }

func (sp *secPass) run() {
	p, s := sp.p, sp.s
	r := s.Rules
	sp.lib, sp.missingAt, sp.unholdable = map[string]*Track{}, map[string]*Track{}, map[string]bool{}
	sp.at, sp.atLib, sp.handled = map[string][]*File{}, map[*File]*Track{}, map[*File]bool{}
	sp.satisfied, sp.filled, sp.kept = map[string]*File{}, map[string]bool{}, map[string]bool{}
	sp.copyOf = map[*File]*Track{}
	tracks := p.cat.Sorted()
	for _, t := range tracks {
		if t.State == Missing {
			continue
		}
		k := r.Key(t.Path)
		if err := r.CanHold(t.Path); err != nil {
			sp.unholdable[k] = true
			sp.incomplete = true
			sp.note(Action{Rule: 12, Op: OpIncomplete, Source: s.ID, Path: t.Path, FileID: t.FileID,
				Reason: "this Secondary cannot hold the Library Path (" + err.Error() + "): rename the file on the Primary"})
			continue
		}
		if u, ok := sp.lib[k]; ok {
			sp.unholdable[k] = true
			sp.incomplete = true
			sp.note(Action{Rule: 12, Op: OpIncomplete, Source: s.ID, Path: t.Path, FileID: t.FileID,
				Reason: fmt.Sprintf("this Secondary ignores case, and the Library has %s and %s: rename one on the Primary", u.Path, t.Path)})
			continue
		}
		sp.lib[k] = t
	}
	for k := range sp.unholdable {
		delete(sp.lib, k)
	}
	for _, t := range tracks {
		if t.State == Missing {
			if k := r.Key(t.Path); sp.lib[k] == nil {
				sp.missingAt[k] = t
			}
		}
	}
	sp.libAudio, sp.delAudio = map[string]bool{}, map[string]bool{}
	for _, t := range tracks {
		if t.AudioHash != "" && t.State != Missing {
			sp.libAudio[t.AudioHash] = true
		}
	}
	for _, d := range p.cat.Deletions {
		if d.AudioHash != "" {
			sp.delAudio[d.AudioHash] = true
		}
	}

	var files []*File
	for i := range s.Files {
		f := &s.Files[i]
		if Ignored(f.Path) {
			continue
		}
		k := r.Key(f.Path)
		if !f.Settled {
			sp.kept[k] = true
			sp.waiting = true
			sp.note(Action{Rule: 3, Op: OpWait, Source: s.ID, Path: f.Path, Reason: "not Settled"})
			continue
		}
		if sp.unholdable[k] {
			sp.kept[k] = true // left alone until the Library Path is fixed
			continue
		}
		files = append(files, f)
		sp.at[k] = append(sp.at[k], f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	// Which file is at each Library Path (statement 6).
	for k, fs := range sp.at {
		t := sp.lib[k]
		if t == nil {
			continue
		}
		var exact *File
		for _, f := range fs {
			if f.Path == t.Path {
				exact = f
			}
		}
		switch {
		case exact != nil:
			sp.atLib[exact] = t
		case len(fs) == 1:
			sp.atLib[fs[0]] = t
		default:
			sp.incomplete = true
			sp.kept[k] = true
			for _, f := range fs {
				sp.handled[f] = true
			}
			sp.note(Action{Rule: 13, Op: OpIncomplete, Source: s.ID, Path: t.Path, FileID: t.FileID,
				Reason: "two files here have the name of this Library Path in different Unicode forms: rename or remove one"})
		}
	}
	// Facts: each file needs a hash to be compared at all.
	for _, f := range files {
		if !f.Hashes.Known() {
			sp.needFacts(f, "hash")
		}
	}

	sp.rule13(files)
	sp.rule7(files)
	sp.rule14(files)
	sp.rule15(files)
	sp.rule16(files)
	sp.rule17(files)
	sp.rule18(files)
	sp.fill()
	sp.finish()
}

func (sp *secPass) needFacts(f *File, what string) {
	if sp.handled[f] {
		return
	}
	sp.handled[f] = true
	sp.kept[sp.s.Rules.Key(f.Path)] = true
	sp.waiting = true
	sp.note(Action{Rule: 3, Op: OpNeedFacts, Source: sp.s.ID, Path: f.Path, Reason: what})
}

// destructive checks that MediaLayer may remove or replace f: its hashes
// are fresh (Part 3, "Fresh facts").
func (sp *secPass) destructive(f *File) bool {
	if f.Fresh {
		return true
	}
	sp.needFacts(f, "a fresh hash, before MediaLayer removes or replaces the file")
	return false
}

func (sp *secPass) trash(rule int, f *File, why string) {
	sp.handled[f] = true
	sp.sa.trash = append(sp.sa.trash, Action{Rule: rule, Op: OpTrash, Source: sp.s.ID, Path: f.Path, Reason: why})
}

func (sp *secPass) moveTo(rule int, f *File, t *Track, why string) {
	a := Action{Rule: rule, Op: OpMove, Source: sp.s.ID, Path: f.Path, To: t.Path, FileID: t.FileID, Reason: why}
	sp.arrivals = append(sp.arrivals, arrival{sp.s.Rules.Key(t.Path), a})
}

// Rule 13: the file is the same as the Library file at its path.
func (sp *secPass) rule13(files []*File) {
	for _, f := range files {
		t := sp.atLib[f]
		if sp.handled[f] || t == nil || !t.IsCurrent(f.Hashes) {
			continue
		}
		sp.handled[f] = true
		sp.satisfied[t.FileID] = f
		sp.kept[sp.s.Rules.Key(t.Path)] = true
		if sp.s.Rules.CaseInsensitive && sameButCase(f.Path, t.Path) {
			// A rename to the exact case: a move, no data over the network.
			sp.sa.moves = append(sp.sa.moves, Action{Rule: 13, Op: OpMove, Source: sp.s.ID, Path: f.Path, To: t.Path,
				FileID: t.FileID, Reason: "the case of the name is different from the Library Path"})
		}
	}
}

// Rule 7: the file at the path a Writer deleted, if its File Hash is in
// the entry's File History. Rule 13 has priority: a file that is the
// same as a Library file at that path is never removed.
func (sp *secPass) rule7(files []*File) {
	for _, d := range sp.p.cat.Deletions {
		for _, f := range sp.at[sp.s.Rules.Key(d.Path)] {
			if sp.handled[f] || !d.Has(f.Hashes) {
				continue
			}
			if t := sp.atLib[f]; t != nil && t.IsCurrent(f.Hashes) {
				continue
			}
			if sp.neededCopy(f.Hashes) {
				// The same bytes are a Library file at another path that this
				// Secondary lacks (the file was deleted at one path, and is in
				// the Library at another): rule 15 moves it there, with no data
				// over the network.
				continue
			}
			if sp.destructive(f) {
				sp.trash(7, f, fmt.Sprintf("deleted in MediaLayer on %s", d.DeletedAt.Format("2006-01-02")))
			}
		}
	}
}

// neededCopy reports bytes that are the current version of a Library
// file with no copy at its Library Path on this Secondary yet.
func (sp *secPass) neededCopy(h Hashes) bool {
	for _, t := range sp.p.cat.Tracks {
		if t.State != Missing && t.IsCurrent(h) && sp.satisfied[t.FileID] == nil && !sp.unholdable[sp.s.Rules.Key(t.Path)] {
			return true
		}
	}
	return false
}

// Rule 14: the file is at the path of a Missing Track: kept.
func (sp *secPass) rule14(files []*File) {
	for _, f := range files {
		if sp.handled[f] || sp.atLib[f] != nil {
			continue
		}
		k := sp.s.Rules.Key(f.Path)
		m := sp.missingAt[k]
		if m == nil {
			continue
		}
		sp.handled[f] = true
		sp.kept[k] = true
		if !m.Has(f.Hashes) {
			sp.note(Action{Rule: 14, Op: OpPossible, Source: sp.s.ID, Path: f.Path, FileID: m.FileID,
				Reason: "a file at the path of a Missing Track: restore that file?"})
		}
	}
}

// matches15 are the Library files of whose File History f is a copy:
// a version with the track's audio, or any version at the track's own
// Library Path.
func (sp *secPass) matches15(f *File) []*Track {
	var out []*Track
	for _, t := range sp.withHashes(f.Hashes, sp.atLib[f]) {
		if t.State == Missing || sp.unholdable[sp.s.Rules.Key(t.Path)] {
			continue
		}
		if t.sameAudioVersion(f.Hashes) || (sp.atLib[f] == t && t.Has(f.Hashes)) {
			out = append(out, t)
		}
	}
	return out
}

// Rule 15: a copy of a Library file, at a different path or in an
// older version. Copies of the current version are placed first, then
// older versions, the file already at the Library Path first.
func (sp *secPass) rule15(files []*File) {
	type cand struct {
		f  *File
		ts []*Track
	}
	var cands []cand
	for _, f := range files {
		if sp.handled[f] || sp.albumCompanion(f) {
			continue
		}
		if ts := sp.matches15(f); len(ts) > 0 {
			cands = append(cands, cand{f, ts})
		}
	}
	assigned := map[*File]*Track{}
	// Pass A: copies of the current version.
	for _, c := range cands {
		for _, t := range c.ts {
			if t.IsCurrent(c.f.Hashes) && sp.satisfied[t.FileID] == nil {
				assigned[c.f], sp.satisfied[t.FileID] = t, c.f
				break
			}
		}
	}
	// Pass B: older versions, the one at its own Library Path first.
	for _, c := range cands {
		if t := sp.atLib[c.f]; assigned[c.f] == nil && t != nil && sp.satisfied[t.FileID] == nil && t.Has(c.f.Hashes) {
			assigned[c.f], sp.satisfied[t.FileID] = t, c.f
		}
	}
	for _, c := range cands {
		if assigned[c.f] != nil {
			continue
		}
		for _, t := range c.ts {
			if sp.satisfied[t.FileID] == nil {
				assigned[c.f], sp.satisfied[t.FileID] = t, c.f
				break
			}
		}
	}
	for _, c := range cands {
		f := c.f
		t := assigned[f]
		if t == nil {
			sp.copyOf[f] = c.ts[0]
			if sp.destructive(f) {
				lp := c.ts[0].Path
				sp.trash(15, f, fmt.Sprintf("already in the Library at %s", lp))
			}
			continue
		}
		sp.handled[f] = true
		k := sp.s.Rules.Key(t.Path)
		if sp.s.Rules.Key(f.Path) != k {
			sp.moveTo(15, f, t, "a copy of the Library file at a different path")
		}
		if !t.IsCurrent(f.Hashes) {
			sp.replace(15, f, t, "an older version of the Library file")
		} else if sp.s.Rules.Key(f.Path) == k {
			sp.kept[k] = true // in place
		}
	}
}

// replace replaces f (at or arriving at t's Library Path) with the
// current Library file, once that file passed the Check.
func (sp *secPass) replace(rule int, f *File, t *Track, why string) {
	k := sp.s.Rules.Key(t.Path)
	src, ok := sp.p.sourceFor(t, sp.s)
	if !t.Verified || !ok || !f.Fresh || sp.p.paused[t.FileID] {
		sp.kept[k] = true
		sp.waiting = true
		reason := "waits until the Library file passes the Check"
		switch {
		case !ok:
			reason = "no reachable Source has the current Library file"
		case !f.Fresh:
			reason = "needs a fresh hash before MediaLayer replaces it"
			// The Syncer reads the file, and the next round replaces it.
			sp.note(Action{Rule: 3, Op: OpNeedFacts, Source: sp.s.ID, Path: f.Path, FileID: t.FileID, Reason: "a fresh hash, before MediaLayer replaces the file"})
		case sp.p.paused[t.FileID]:
			reason = "the change of the Library file waits for the user"
		}
		sp.note(Action{Rule: rule, Op: OpWait, Source: sp.s.ID, Path: t.Path, FileID: t.FileID, Reason: reason})
		sp.filled[t.FileID] = true // pending: no other copy is planned
		return
	}
	sp.filled[t.FileID] = true
	sp.p.used[src] = true
	// The executor moves the file at the path to the Trash first (rule 4).
	a := Action{Rule: rule, Op: OpCopy, Source: sp.s.ID, Path: t.Path, To: t.Path, From: src, FileID: t.FileID,
		Hashes: t.Hashes, Reason: why}
	sp.arrivals = append(sp.arrivals, arrival{k, a})
}

// Rule 16: a Deleted File. Only versions with the deleted track's audio
// count, as in rule 15.
func (sp *secPass) rule16(files []*File) {
	for _, f := range files {
		if sp.handled[f] {
			continue
		}
		for _, d := range sp.p.cat.Deletions {
			if !deletedVersion(d, f.Hashes) {
				continue
			}
			if sp.destructive(f) {
				sp.trash(16, f, fmt.Sprintf("deleted in MediaLayer on %s; to get it back, use Restore in the Trash view",
					d.DeletedAt.Format("2006-01-02")))
			}
			break
		}
	}
}

func deletedVersion(d *Deletion, h Hashes) bool {
	for _, v := range d.History {
		if v.Same(h) && (v.Audio == "" || d.AudioHash == "" || v.Audio == d.AudioHash) {
			return true
		}
	}
	return false
}

// importBlocked reports why an import from this Secondary can't be done
// now, or "".
func (sp *secPass) importBlocked() string {
	switch {
	case sp.s.ImportsOff:
		return "imports are off for this Secondary"
	case sp.importStop:
		return "more than 100 imports in one day: MediaLayer asks first"
	}
	if !sp.s.FirstSync && !sp.s.ImportsApproved && sp.s.ImportsToday+sp.imports >= ImportLimit {
		sp.importStop = true
		sp.note(Action{Rule: 18, Op: OpPauseImports, Source: sp.s.ID,
			Reason: "this Secondary has more than 100 files to import in one day: continue the imports?"})
		return "more than 100 imports in one day: MediaLayer asks first"
	}
	return ""
}

// Rule 17: the file is at a Library Path, and is not the same file.
func (sp *secPass) rule17(files []*File) {
	for _, f := range files {
		t := sp.atLib[f]
		if sp.handled[f] || t == nil {
			continue
		}
		audio, known := f.IsAudio()
		if !known {
			sp.needFacts(f, "decode")
			continue
		}
		if audio && f.AudioHash == "" {
			sp.needFacts(f, "audio hash")
			continue
		}
		if m := sp.missingCopy(f); m != nil && rule9Can(m, f) {
			// A copy of a Missing Track that rule 9 does not restore in this
			// Sync: kept, never imported as a new file.
			sp.handled[f] = true
			sp.kept[sp.s.Rules.Key(f.Path)] = true
			sp.incomplete = true
			sp.note(Action{Rule: 9, Op: OpWait, Source: sp.s.ID, Path: f.Path, FileID: m.FileID,
				Reason: "a copy of the Missing Track " + m.Path + ", kept until that track is restored, relinked or deleted"})
			continue
		}
		if audio && !sp.libAudio[f.AudioHash] && !sp.delAudio[f.AudioHash] {
			// A different recording: imported first, with a suffix, and
			// moved on this Secondary to its new Library Path, so nothing
			// is copied back over the network.
			if f.Hashes.SHA256 == "" {
				sp.needFacts(f, "file hash, before an import")
				continue
			}
			if why := sp.importBlocked(); why != "" {
				sp.handled[f] = true
				sp.kept[sp.s.Rules.Key(f.Path)] = true
				sp.incomplete = true
				sp.note(Action{Rule: 17, Op: OpNotImported, Source: sp.s.ID, Path: f.Path,
					Reason: "a different recording at a Library Path, not imported (" + why + "): Import or Move to Trash"})
				continue
			}
			nt := sp.importFile(17, f, WithSuffix(t.Path, 2))
			sp.handled[f] = true
			sp.moveTo(17, f, nt, "imported to the Primary with a suffix: moved to its new Library Path")
			continue
		}
		if !sp.destructive(f) {
			continue
		}
		sp.handled[f] = true
		if g := sp.satisfied[t.FileID]; g != nil {
			if t.IsCurrent(g.Hashes) {
				// Rule 15 moves a copy of the Library file here: this file
				// goes to the Trash first, and nothing is copied.
				sp.trash(17, f, "not the same as the Library file at this path; a copy on this Secondary replaces it")
			}
			// Else an older version moves here: when its replacement goes
			// ahead, the move puts this file in the Trash first; when it
			// waits, nothing moves and this file stays.
			continue
		}
		sp.replace(17, f, t, "not the same as the Library file at this path")
	}
}

// importFile plans the import of f to the Primary at want (or a free
// path near it), adds the new Library file to the Catalog, and returns
// it.
func (sp *secPass) importFile(rule int, f *File, want string) *Track {
	p := sp.p
	pr := p.in.Primary
	to := FreePath(pr.Rules.Sanitize(want), p.takenOnPrimary, pr.Rules.Key)
	p.primaryTaken[pr.Rules.Key(to)] = true
	t := &Track{FileID: newID(), Path: to, Size: f.Size, Hashes: f.version(), Format: f.Format,
		AudioHash: f.AudioHash, Tags: cloneMap(f.Tags), AddedAt: p.in.Now}
	p.cat.Tracks[t.FileID] = t
	if sp.byHash != nil {
		sp.indexHashes(t)
	}
	if sp.audioDirs != nil && AudioName(t.Path) {
		sp.audioDirs[path.Dir(t.Path)] = true
	}
	if t.AudioHash != "" {
		sp.libAudio[t.AudioHash] = true
	}
	loc := Loc{sp.s.ID, f.Path}
	p.used[loc] = true
	p.imported[t.FileID] = loc
	p.changed[t.FileID] = true
	sp.imports++
	p.plan.Imports[sp.s.ID]++
	reason := "a new file at a New Path"
	if rule == 17 {
		reason = "a different recording at a Library Path"
	}
	if to != want {
		reason += fmt.Sprintf("; imported at %s, as the Primary cannot hold %s or has a file there", to, want)
	}
	p.add(Action{Rule: rule, Op: OpImport, Source: pr.ID, Path: to, To: to, From: loc, FileID: t.FileID,
		Hashes: t.Hashes, Reason: reason})
	p.add(Action{Rule: rule, Op: OpCheck, Source: pr.ID, Path: to, FileID: t.FileID, Hashes: t.Hashes})
	// The new Library file is on this Secondary already.
	k := sp.s.Rules.Key(to)
	sp.lib[k] = t
	sp.satisfied[t.FileID] = f
	return t
}

// Rule 18: the file is at a New Path.
func (sp *secPass) rule18(files []*File) {
	albums := sp.importAlbums(files)
	for _, f := range files {
		if sp.handled[f] {
			continue
		}
		if sp.albumWaits(f.Path) {
			// Its album waits (importAlbums): its companions too, as where
			// they go depends on the album's folder.
			d := sp.unreadAt(albums, f)
			sp.handled[f] = true
			sp.kept[sp.s.Rules.Key(f.Path)] = true
			sp.waiting = true
			sp.note(Action{Rule: 18, Op: OpWait, Source: sp.s.ID, Path: f.Path,
				Reason: "imported once MediaLayer has read the Library's files at " + d + ", which may be this album"})
			continue
		}
		if sp.albumCompanion(f) && sp.companionInPlace(albums, f) {
			continue
		}
		// A file that is a copy of a file imported earlier in this pass is
		// rule 15's. A Companion File of an album is one only in its own
		// album folder: the same cover in two albums is in each.
		if t := sp.currentOf(f); t != nil && (!sp.albumCompanion(f) ||
			sp.p.in.Primary.Rules.Key(t.Path) == sp.p.in.Primary.Rules.Key(sp.p.in.Primary.Rules.Sanitize(sp.importPath(albums, f)))) {
			sp.handled[f] = true
			if sp.destructive(f) {
				sp.trash(15, f, fmt.Sprintf("already in the Library at %s", t.Path))
			}
			continue
		}
		if f.Hashes.SHA256 == "" {
			sp.needFacts(f, "file hash, before an import") // a weak hash found no copy
			continue
		}
		if m := sp.missingCopy(f); m != nil {
			if Lossless(m.Format) && f.Decodes == Unknown {
				sp.needFacts(f, "decode") // rule 9 may restore it once MediaLayer knows
				continue
			}
			// A copy of a Missing Track that rule 9 does not restore in this
			// Sync (it waits): kept, never imported as a new file.
			sp.handled[f] = true
			sp.kept[sp.s.Rules.Key(f.Path)] = true
			sp.note(Action{Rule: 9, Op: OpWait, Source: sp.s.ID, Path: f.Path, FileID: m.FileID,
				Reason: "a copy of the Missing Track " + m.Path + ", kept until that track is restored, relinked or deleted"})
			continue
		}
		if t := sp.unholdableCopy(f); t != nil {
			sp.handled[f] = true
			sp.kept[sp.s.Rules.Key(f.Path)] = true
			sp.note(Action{Rule: 12, Op: OpWait, Source: sp.s.ID, Path: f.Path, FileID: t.FileID,
				Reason: "a copy of the Library file " + t.Path + ", whose path this Secondary cannot hold: kept, not imported; rename the file on the Primary"})
			continue
		}
		var why string
		switch {
		case AudioName(f.Path):
			audio, known := f.IsAudio()
			switch {
			case !known:
				sp.needFacts(f, "decode")
				continue
			case !audio:
				why = "not an Audio File (it does not decode)"
			case f.AudioHash == "":
				sp.needFacts(f, "audio hash")
				continue
			case sp.delAudio[f.AudioHash] && !sp.libAudio[f.AudioHash]:
				why = "a Writer deleted a file with this audio"
			}
		case CompanionName(f.Path) && sp.companionHome(f.Path):
			if !sp.companionPlaced(albums, f) {
				why = "a Companion File of music in more than one folder of the Library"
			}
		default:
			why = "not an Audio File or a Companion File"
		}
		if why == "" {
			why = sp.importBlocked()
		}
		if why == "" {
			if d := sp.unreadAt(albums, f); d != "" {
				sp.handled[f] = true
				sp.kept[sp.s.Rules.Key(f.Path)] = true
				sp.waiting = true
				sp.note(Action{Rule: 18, Op: OpWait, Source: sp.s.ID, Path: f.Path,
					Reason: "imported once MediaLayer has read the Library's files at " + d + ", which may be this file"})
				continue
			}
		}
		sp.handled[f] = true
		if why == "" && sp.p.in.ImportBatch > 0 && sp.p.batchImports >= sp.p.in.ImportBatch {
			// The next Sync imports it.
			sp.kept[sp.s.Rules.Key(f.Path)] = true
			sp.waiting = true
			sp.p.plan.MoreImports = true
			sp.note(Action{Rule: 18, Op: OpWait, Source: sp.s.ID, Path: f.Path,
				Reason: fmt.Sprintf("imported in a later sync, %d files at a time", sp.p.in.ImportBatch)})
			continue
		}
		if why != "" {
			sp.kept[sp.s.Rules.Key(f.Path)] = true
			sp.note(Action{Rule: 18, Op: OpNotImported, Source: sp.s.ID, Path: f.Path, Reason: why})
			continue
		}
		sp.p.batchImports++
		t := sp.importFile(18, f, sp.importPath(albums, f))
		if src, _, _, ok := ImportAlbum(f.Path); ok && albums[sp.s.Rules.Key(src)] != "" {
			t.ImportedFrom = sp.s.ID + ":" + f.Path
		}
		if sp.s.Rules.Key(t.Path) != sp.s.Rules.Key(f.Path) {
			// Statement 7: the Primary took another path; the file here is
			// now a copy at a different path (rule 15).
			sp.moveTo(15, f, t, "imported to the Primary at a different path")
		} else {
			sp.kept[sp.s.Rules.Key(f.Path)] = true
		}
	}
}

// albumWaits reports a file whose album waits for unread files on the
// Primary (importAlbums): its own album folder, or for a companion one
// that holds it.
func (sp *secPass) albumWaits(p string) bool {
	src, _, _, ok := ImportAlbum(p)
	if !ok {
		return false
	}
	if sp.unreadWait[sp.s.Rules.Key(src)] {
		return true
	}
	if AudioName(p) {
		return false
	}
	for _, a := range albumsAbove(p) {
		if sp.unreadWait[sp.s.Rules.Key(a)] {
			return true
		}
	}
	return false
}

// unreadAt returns where on the Primary an unread file may be f already,
// or "": f's album waits for one (importAlbums), or f would go where one
// is.
func (sp *secPass) unreadAt(albums map[string]string, f *File) string {
	if src, rel, _, ok := ImportAlbum(f.Path); ok && sp.unreadWait[sp.s.Rules.Key(src)] {
		return sp.p.in.MusicDir + "/" + rel
	}
	if !AudioName(f.Path) {
		for _, a := range albumsAbove(f.Path) {
			if sp.unreadWait[sp.s.Rules.Key(a)] {
				_, rel := formatFolder(a)
				return sp.p.in.MusicDir + "/" + rel
			}
		}
	}
	pr := sp.p.in.Primary.Rules
	if to := pr.Sanitize(sp.importPath(albums, f)); sp.p.unread[pr.Key(to)] {
		return to
	}
	return ""
}

// albumCompanion reports a file that is not audio and that rule 18 may
// import under music (ImportPath). Such a file, a cover say, is often the
// same in two albums (flac/A/X and alac/A/X): rule 18 places it with its
// album, not rule 15 with whichever Library file has its bytes.
func (sp *secPass) albumCompanion(f *File) bool {
	in := sp.p.in
	return in.MusicDir != "" && CompanionName(f.Path) && !inMediaRoot(f.Path, in.Primary.Rules.Key) &&
		sp.companionHome(f.Path)
}

// companionInPlace handles an albumCompanion f that is a version of the
// Library file at the path rule 18 would import it to, as rule 15 does:
// f is moved there (and replaced, if it is an older version), or trashed
// if that file has its copy here already.
func (sp *secPass) companionInPlace(albums map[string]string, f *File) bool {
	pr := sp.p.in.Primary
	t := sp.lib[sp.s.Rules.Key(pr.Rules.Sanitize(sp.importPath(albums, f)))]
	if t == nil || !t.Has(f.Hashes) {
		return false
	}
	sp.handled[f] = true
	if sp.satisfied[t.FileID] != nil {
		if sp.destructive(f) {
			sp.trash(15, f, fmt.Sprintf("already in the Library at %s", t.Path))
		}
		return true
	}
	sp.satisfied[t.FileID] = f
	sp.moveTo(15, f, t, "a copy of the Library file at a different path")
	if !t.IsCurrent(f.Hashes) {
		sp.replace(15, f, t, "an older version of the Library file")
	}
	return true
}

// importPath is where rule 18 imports f: ImportPath, in the folder
// importAlbums picked for its album.
func (sp *secPass) importPath(albums map[string]string, f *File) string {
	in := sp.p.in
	want := ImportPath(in.MusicDir, f.Path, in.Primary.Rules.Key)
	if want == f.Path {
		return want
	}
	if src, _, _, ok := ImportAlbum(f.Path); ok {
		if d, ok := albums[sp.s.Rules.Key(src)]; ok {
			return d + f.Path[len(src):]
		}
		if !AudioName(f.Path) {
			if d, ok := sp.companionFolder(albums, f.Path); ok && d != "" {
				return d
			}
		}
	}
	return want
}

// albumsAbove are the folders above p's album folder (ImportAlbum) that
// may be albums themselves, nearest first, up to the first folder under
// the format folder.
func albumsAbove(p string) []string {
	src, _, _, ok := ImportAlbum(p)
	if !ok {
		return nil
	}
	var out []string
	for a := path.Dir(src); strings.Contains(a, "/"); a = path.Dir(a) {
		out = append(out, a)
	}
	return out
}

// companionPlaced reports whether rule 18 has a folder for a Companion
// File f: not when its album's tracks went to several folders, when
// the albums beside it did, or when they share their folder with
// another format's edition (companionFolder).
func (sp *secPass) companionPlaced(albums map[string]string, f *File) bool {
	src, _, _, ok := ImportAlbum(f.Path)
	if !ok {
		return true
	}
	if sp.noHome[sp.s.Rules.Key(src)] {
		return false
	}
	for _, a := range albumsAbove(f.Path) {
		if sp.noHome[sp.s.Rules.Key(a)] {
			return false
		}
	}
	if _, own := albums[sp.s.Rules.Key(src)]; own {
		return true
	}
	_, ok = sp.companionFolder(albums, f.Path)
	return ok
}

// companionFolder places a Companion File whose own album folder
// (ImportAlbum) holds no audio, by the albums around it: in a folder
// inside an album ("flac/X/Scans", where flac/X is the album) it goes
// into that album's folder; in a folder that holds albums ("flac/Box"
// beside "flac/Box/CD1") it goes beside their folders. d is "" where
// neither gives a folder (the plain path is right); ok is false where
// the albums beside it went to different folders, so no path is right.
func (sp *secPass) companionFolder(albums map[string]string, p string) (d string, ok bool) {
	sk := sp.s.Rules.Key
	for a := path.Dir(p); strings.Contains(a, "/"); a = path.Dir(a) {
		if to, ok := albums[sk(a)]; ok {
			return to + p[len(a):], true
		}
	}
	dir := sk(path.Dir(p))
	parent := ""
	for k, to := range albums {
		if path.Dir(k) != dir {
			continue
		}
		if parent != "" && sp.p.in.Primary.Rules.Key(parent) != sp.p.in.Primary.Rules.Key(path.Dir(to)) {
			return "", false
		}
		parent = path.Dir(to)
	}
	if parent == "" {
		return "", true
	}
	// Disc folders of the same box in two format folders share that
	// parent: its booklet is the one of the edition whose discs took the
	// plain names (importAlbums: FLAC first, then by folder); another
	// edition's isn't imported.
	format, _ := formatFolder(dir)
	first := func(a, b string) bool { // a's edition before b's
		fa, _ := formatFolder(a)
		fb, _ := formatFolder(b)
		if x, y := strings.EqualFold(fa, "flac"), strings.EqualFold(fb, "flac"); x != y {
			return x
		}
		return a < b
	}
	for k := range albums {
		if path.Dir(k) != dir {
			continue
		}
		_, rel := formatFolder(k)
		for k2 := range albums {
			f2, rel2 := formatFolder(k2)
			if !strings.EqualFold(f2, format) && rel2 == rel && first(k2, k) {
				return "", false
			}
		}
	}
	return parent + "/" + path.Base(p), true
}

// importAlbums picks the folder on the Primary for each album folder on
// this Secondary that rule 18 may import under music (ImportAlbum), by
// the Secondary's key of the album's folder there:
//   - An album with files already in the Library, all in one album
//     folder, goes on there: its new files join the rest of it. Those
//     are its files here that are a Library file (rules 13, 15), and the
//     files imported from it before (Track.ImportedFrom), as when a Sync
//     stopped part way through an album.
//   - Otherwise it goes to music/Artist/Album, the format folder dropped,
//     so artists merge. Where that folder is on the Primary already, or
//     two albums here would share it (flac/A/X and alac/A/X), the album
//     goes to a folder of its own with a suffix: the format folder's
//     name ("X (ALAC)"), else a number ("X (2)"). A FLAC album keeps the
//     plain name before the others.
func (sp *secPass) importAlbums(files []*File) map[string]string {
	p, in := sp.p, sp.p.in
	sp.noHome = map[string]bool{}
	if in.MusicDir == "" {
		return nil
	}
	pk, sk := in.Primary.Rules.Key, sp.s.Rules.Key
	type album struct{ src, rel, format string }
	albums := map[string]album{}
	// An album is a folder with audio files, and a file still to place.
	audio := map[string]int{} // audio files of each album here
	for _, f := range files {
		if AudioName(f.Path) && !inMediaRoot(f.Path, pk) {
			if src, _, _, ok := ImportAlbum(f.Path); ok {
				audio[sk(src)]++
			}
		}
	}
	// Albums whose audio was imported from here before, all of it in an
	// earlier batch, are albums still for the companions left: they
	// follow it to its folder (below).
	before := map[string]bool{}
	mine := sp.s.ID + ":"
	for _, t := range p.cat.Tracks {
		if from, ok := strings.CutPrefix(t.ImportedFrom, mine); ok && t.State != Missing && AudioName(from) {
			if src, _, _, ok := ImportAlbum(from); ok {
				before[sk(src)] = true
			}
		}
	}
	// A folder right in a format folder is an album only if no album
	// is in it: flac/Artist/song.flac is a track loose in an artist's
	// folder when flac/Artist/Album is beside it.
	artists := map[string]bool{}
	for _, m := range []map[string]bool{boolKeys(audio), before} {
		for k := range m {
			if i := strings.LastIndexByte(k, '/'); i > 0 {
				artists[k[:i]] = true
			}
		}
	}
	for _, f := range files {
		if sp.handled[f] || inMediaRoot(f.Path, pk) {
			continue
		}
		if src, rel, format, ok := ImportAlbum(f.Path); ok && (audio[sk(src)] > 0 || before[sk(src)]) &&
			(strings.Contains(rel, "/") || !artists[sk(src)]) {
			albums[sk(src)] = album{src, rel, format}
		} else if ok && !AudioName(f.Path) {
			// A companion in a folder inside an album ("flac/X/Scans"
			// of the album flac/X) makes that album one to place, even
			// when nothing else of it is left here.
			for _, a := range albumsAbove(f.Path) {
				format, rel := formatFolder(a)
				if (audio[sk(a)] > 0 || before[sk(a)]) && (strings.Contains(rel, "/") || !artists[sk(a)]) {
					albums[sk(a)] = album{a, rel, format}
					break
				}
			}
		}
	}
	if len(albums) == 0 {
		return nil
	}
	out := map[string]string{}
	// Albums partly in the Library already.
	follow, split, matched := map[string]string{}, map[string]bool{}, map[string]int{}
	// addFollow: the file here at from is the Library file t. The
	// album's folder on the Primary is t's path less from's path inside
	// the album. It tells nothing unless that is the end of t's path, and
	// the rest is a folder under music as deep as the album's: in a tree
	// a level deeper (Music/Artist/Album), "Music/Artist" is no album.
	addFollow := func(from string, t *Track) bool {
		src, rel, _, ok := ImportAlbum(from)
		if !ok {
			return false
		}
		k := sk(src)
		if _, ok := albums[k]; !ok {
			return false
		}
		inner := strings.Split(from[len(src)+1:], "/")
		names := strings.Split(t.Path, "/")
		n := len(names) - len(inner)
		if n < 1 {
			return false
		}
		for i, name := range inner {
			if pk(in.Primary.Rules.Sanitize(name)) != pk(names[n+i]) {
				return false
			}
		}
		d := strings.Join(names[:n], "/")
		if !strings.HasPrefix(pk(d), pk(in.MusicDir+"/")) || strings.Count(d, "/") != strings.Count(in.MusicDir+"/"+rel, "/") {
			return false
		}
		if prev, ok := follow[k]; ok && pk(prev) != pk(d) {
			split[k] = true
		}
		follow[k] = d
		return true
	}
	// Its audio files here that are Library files, if they are at least
	// half of its audio files here: one track that is a copy of another
	// album's (a compilation) doesn't take the album there.
	// Its copies that rule 15 trashed count too: a second tree of an
	// album the Library has.
	// A file new to the Library in this Sync, at the album's own folder,
	// counts whatever the share: an import that stopped before the
	// Catalog was saved leaves the album's first files like that.
	cut := map[string]bool{}
	evidence := func(f *File, t *Track) {
		if t != nil && AudioName(f.Path) && !inMediaRoot(f.Path, pk) && addFollow(f.Path, t) {
			src, rel, _, _ := ImportAlbum(f.Path)
			matched[sk(src)]++
			if in.Catalog.Tracks[t.FileID] == nil && albumFolder(pk(in.Primary.Rules.Sanitize(in.MusicDir+"/"+rel)), pk(follow[sk(src)])) {
				cut[sk(src)] = true
			}
		}
	}
	for id, f := range sp.satisfied {
		evidence(f, p.cat.Tracks[id])
	}
	for f, t := range sp.copyOf {
		evidence(f, t)
	}
	for k, n := range matched {
		if 2*n < audio[k] && !cut[k] {
			delete(follow, k)
			delete(split, k)
		}
	}
	// Its files imported before (a Sync that stopped part way through).
	for _, t := range p.cat.Tracks {
		if from, ok := strings.CutPrefix(t.ImportedFrom, mine); ok && t.State != Missing {
			addFollow(from, t)
		}
	}
	// Folders on the Primary, by its key.
	held := map[string]bool{}
	hold := func(k string) {
		for i := strings.LastIndexByte(k, '/'); i > 0; i = strings.LastIndexByte(k[:i], '/') {
			if held[k[:i]] {
				break
			}
			held[k[:i]] = true
		}
	}
	for k := range p.primaryTaken {
		hold(k)
	}
	for _, t := range p.cat.Tracks {
		hold(pk(t.Path))
	}
	// Names as the Primary holds them, so that two names it holds as one
	// are one.
	san := in.Primary.Rules.Sanitize
	byDir := map[string][]string{}
	// Folders that hold a Primary file not yet read: it may be this
	// album, imported by a Sync that stopped before it saved the Catalog.
	unreadIn := map[string]bool{}
	for k := range p.unread {
		for i := strings.LastIndexByte(k, '/'); i > 0; i = strings.LastIndexByte(k[:i], '/') {
			unreadIn[k[:i]] = true
		}
	}
	sp.unreadWait = map[string]bool{}
	for k, a := range albums {
		if d, ok := follow[k]; ok && !split[k] {
			out[k] = d
			continue
		}
		if audio[k] == 0 {
			// Only companions left, and no one folder their album went
			// to: they are not imported, as no folder is theirs.
			sp.noHome[k] = true
			continue
		}
		d := pk(san(in.MusicDir + "/" + a.rel))
		if unreadIn[d] || unreadSuffixed(unreadIn, d) {
			sp.unreadWait[k] = true // until they are read; no other folder meanwhile
			continue
		}
		byDir[d] = append(byDir[d], k)
	}
	dirs := make([]string, 0, len(byDir))
	for d, ks := range byDir {
		dirs = append(dirs, d)
		sort.Slice(ks, func(i, j int) bool {
			a, b := albums[ks[i]], albums[ks[j]]
			fa, fb := strings.EqualFold(a.format, "flac"), strings.EqualFold(b.format, "flac")
			if fa != fb {
				return fa
			}
			return a.src < b.src
		})
	}
	sort.Strings(dirs)
	// The plain names first, so that no suffix takes one.
	var rest []string
	for _, d := range dirs {
		k := byDir[d][0]
		if held[d] {
			rest = append(rest, byDir[d]...)
			continue
		}
		held[d] = true
		out[k] = san(in.MusicDir + "/" + albums[k].rel)
		rest = append(rest, byDir[d][1:]...)
	}
	for _, k := range rest {
		a := albums[k]
		base := in.MusicDir + "/" + a.rel
		var d string
		if a.format != "" {
			d = san(base + " (" + strings.ToUpper(a.format) + ")")
		}
		for n := 2; d == "" || held[pk(d)]; n++ {
			d = san(fmt.Sprintf("%s (%d)", base, n))
		}
		held[pk(d)] = true
		out[k] = d
	}
	return out
}

func boolKeys(m map[string]int) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// albumFolder reports whether d is the album folder plain, or plain
// with a suffix that importAlbums gives an album whose name is taken
// ("X (ALAC)", "X (2)"); "X (Deluxe)" is another album.
func albumFolder(plain, d string) bool {
	if d == plain {
		return true
	}
	rest, ok := strings.CutPrefix(d, plain+" (")
	if !ok {
		return false
	}
	suffix, ok := strings.CutSuffix(rest, ")")
	if !ok || suffix == "" {
		return false
	}
	if slices.ContainsFunc(FormatFolders, func(f string) bool { return strings.EqualFold(f, suffix) }) {
		return true
	}
	return strings.Trim(suffix, "0123456789") == "" // " (2)"
}

// unreadSuffixed reports whether any of the folders in unread is the
// album folder plain with a suffix.
func unreadSuffixed(unread map[string]bool, plain string) bool {
	for d := range unread {
		if d != plain && albumFolder(plain, d) {
			return true
		}
	}
	return false
}

// rule9Can reports a copy that rule 9 (copyOf) can restore for m: its
// current version, or an older one that decodes (for a lossless track,
// known to decode).
func rule9Can(m *Track, f *File) bool {
	switch {
	case m.IsCurrent(f.Hashes):
		return true
	case Lossless(m.Format):
		return f.Decodes == Yes
	}
	return f.Decodes != No
}

// unholdableCopy is the Library file that f's bytes are, at a Library
// Path this Secondary cannot hold (rule 12), or nil. Such a file is
// already in the Library: importing it would add it again, under the
// name the server shows for it (such as Samba's "LS5F7K~B" for a name
// with a colon).
func (sp *secPass) unholdableCopy(f *File) *Track {
	for _, t := range sp.withHashes(f.Hashes, nil) {
		if t.State != Missing && sp.unholdable[sp.s.Rules.Key(t.Path)] && t.Has(f.Hashes) {
			return t
		}
	}
	return nil
}

func (sp *secPass) missingCopy(f *File) *Track {
	for _, t := range sp.withHashes(f.Hashes, nil) {
		if t.State == Missing && t.Has(f.Hashes) {
			return t
		}
	}
	return nil
}

func (sp *secPass) currentOf(f *File) *Track {
	for _, t := range sp.withHashes(f.Hashes, nil) {
		if t.State != Missing && t.IsCurrent(f.Hashes) && sp.satisfied[t.FileID] != nil && sp.satisfied[t.FileID] != f {
			return t
		}
	}
	return nil
}

// libraryHas reports whether the Library has audio at the folder that
// d, a folder here at, inside or above the album folder src (rel under
// music), is imported to: an album the Library had before, its audio
// here moved into place (rule 15) rather than imported. Inside the album
// any audio below counts; at or above it, as for "Album/Artwork" in a
// one-folder album, only a folder with audio right in it and none in
// folders below, so an artist's folder doesn't. Not where the Library has the album twice, "X" and
// "X (ALAC)": which edition is which isn't known.
func (sp *secPass) libraryHas(d, src, rel string) bool {
	pr := sp.p.in.Primary.Rules
	at := func(q string) string {
		_, r := formatFolder(q)
		return pr.Key(pr.Sanitize(sp.p.in.MusicDir + "/" + r))
	}
	k := at(d)
	if sp.libSuffix[k] || sp.libSuffix[at(src)] {
		return false
	}
	if len(d) > len(src) || (len(d) == len(src) && strings.Contains(rel, "/")) {
		return sp.libIn[k]
	}
	return sp.libDirs[k] && !sp.libNested[k] // an album's folder, not an artist's
}

// companionHome reports whether a file named as a Companion File at p
// is one: it is in a folder with Audio Files, on this Secondary or in the
// Library, or in a folder below a format folder (such as flac/) that has
// Audio Files somewhere inside it, here or imported from here before
// (Track.ImportedFrom), or in the Library at the folder it is imported
// to. So an album's covers go with it when its audio went in an earlier
// batch or was in the Library already, and so do its Artwork or Scans
// folder, a box set's booklet and artwork beside its disc folders, and
// an artist's picture.
func (sp *secPass) companionHome(p string) bool {
	sk := sp.s.Rules.Key
	if sp.audioDirs == nil {
		sp.audioDirs, sp.audioIn = map[string]bool{}, map[string]bool{}
		// in marks the folder of a, an audio file here, and every folder
		// above it.
		in := func(a string) {
			for d := path.Dir(sk(a)); d != "." && d != "/" && !sp.audioIn[d]; d = path.Dir(d) {
				sp.audioIn[d] = true
			}
		}
		for i := range sp.s.Files {
			if AudioName(sp.s.Files[i].Path) {
				sp.audioDirs[path.Dir(sp.s.Files[i].Path)] = true
				in(sp.s.Files[i].Path)
			}
		}
		sp.libIn, sp.libDirs, sp.libNested, sp.libSuffix = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		pk := sp.p.in.Primary.Rules.Key
		mine := sp.s.ID + ":"
		for _, t := range sp.p.cat.Tracks {
			if AudioName(t.Path) {
				sp.audioDirs[path.Dir(t.Path)] = true
				if t.State != Missing {
					sp.libDirs[path.Dir(pk(t.Path))] = true
					for d := path.Dir(path.Dir(pk(t.Path))); d != "." && d != "/" && !sp.libNested[d]; d = path.Dir(d) {
						sp.libNested[d] = true
					}
					for d := path.Dir(pk(t.Path)); d != "." && d != "/" && !sp.libIn[d]; d = path.Dir(d) {
						sp.libIn[d] = true
					}
				}
				if from, ok := strings.CutPrefix(t.ImportedFrom, mine); ok && t.State != Missing {
					sp.audioDirs[path.Dir(from)] = true
					in(from)
				}
			}
		}
		for d := range sp.libIn {
			if i := strings.LastIndex(d, " ("); i > 0 && albumFolder(d[:i], d) {
				sp.libSuffix[d[:i]] = true
			}
		}
	}
	if sp.audioDirs[path.Dir(p)] {
		return true
	}
	if inMediaRoot(p, sp.p.in.Primary.Rules.Key) {
		return false
	}
	src, rel, _, ok := ImportAlbum(p)
	if !ok {
		return false // right in a format folder, or at the top
	}
	format, rest := formatFolder(p)
	if format == "" {
		return false // a folder of any kind: only beside its audio
	}
	top, _, _ := strings.Cut(rest, "/")
	top = sk(format + "/" + top)
	in := sp.p.in
	for d := path.Dir(p); ; d = path.Dir(d) {
		if sp.audioIn[sk(d)] {
			return true
		}
		// Its album, or a folder inside it, has audio in the Library at
		// the path it is imported to: an album that was there before,
		// its files here moved into place (rule 15) rather than imported.
		if in.MusicDir != "" && sp.libraryHas(d, src, rel) {
			return true
		}
		if sk(d) == top || !strings.Contains(d, "/") {
			return false
		}
	}
}

// withHashes are the tracks that may be the bytes h, in Catalog.Sorted
// order: those with a version that shares a hash with h, and also, if
// not nil. The callers check which of them are.
func (sp *secPass) withHashes(h Hashes, also *Track) []*Track {
	if sp.byHash == nil {
		sp.byHash = map[string][]*Track{}
		for _, t := range sp.p.cat.Tracks {
			sp.indexHashes(t)
		}
	}
	seen := map[*Track]bool{}
	var out []*Track
	add := func(t *Track) {
		if t != nil && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, k := range hashKeys(h) {
		for _, t := range sp.byHash[k] {
			add(t)
		}
	}
	add(also)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].FileID < out[j].FileID
	})
	return out
}

func (sp *secPass) indexHashes(t *Track) {
	for _, v := range t.Versions() {
		for _, k := range hashKeys(v) {
			sp.byHash[k] = append(sp.byHash[k], t)
		}
	}
}

func hashKeys(h Hashes) []string {
	if h.Empty() {
		return nil // every empty file has these hashes
	}
	var ks []string
	if h.SHA256 != "" {
		ks = append(ks, "s:"+h.SHA256)
	}
	if h.SHA1 != "" {
		ks = append(ks, "1:"+h.SHA1)
	}
	if h.MD5 != "" {
		ks = append(ks, "m:"+h.MD5)
	}
	return ks
}

// fill copies each Library file that this Secondary will not have at its
// Library Path (rules 11, 12 and 18).
func (sp *secPass) fill() {
	p, s := sp.p, sp.s
	for _, t := range p.cat.Sorted() {
		k := s.Rules.Key(t.Path)
		if t.State == Missing || sp.unholdable[k] || sp.satisfied[t.FileID] != nil || sp.filled[t.FileID] {
			continue
		}
		if p.paused[t.FileID] {
			continue // the Secondary keeps its copy until the user decides
		}
		rule := 12
		if p.changed[t.FileID] && !p.isNew(t) {
			rule = 11
		}
		if _, ok := p.imported[t.FileID]; ok {
			rule = 18
		}
		// After "Restore from Trash", a copy in this Secondary's Trash.
		if t.FromTrash {
			found := false
			for i := range s.Trash {
				tf := &s.Trash[i]
				if t.IsCurrent(tf.Hashes) && !p.used[Loc{s.ID, tf.Path}] { // one move for one copy
					sp.filled[t.FileID] = true
					p.used[Loc{s.ID, tf.Path}] = true
					sp.arrivals = append(sp.arrivals, arrival{k, Action{Rule: 12, Op: OpMove, Source: s.ID,
						Path: tf.Path, To: t.Path, FileID: t.FileID, Reason: "restored from the Trash"}})
					found = true
					break
				}
			}
			if found {
				continue
			}
		}
		src, ok := p.sourceFor(t, s)
		if !ok {
			sp.incomplete = true
			sp.note(Action{Rule: rule, Op: OpWait, Source: s.ID, Path: t.Path, FileID: t.FileID,
				Reason: "no reachable Source has the Library file"})
			continue
		}
		sp.filled[t.FileID] = true
		p.used[src] = true
		sp.arrivals = append(sp.arrivals, arrival{k, Action{Rule: rule, Op: OpCopy, Source: s.ID, Path: t.Path,
			To: t.Path, From: src, FileID: t.FileID, Hashes: t.Hashes}})
	}
}

func (p *planner) isNew(t *Track) bool {
	for _, a := range p.primary {
		if a.FileID == t.FileID && (a.Op == OpAddTrack || a.Op == OpImport) {
			return true
		}
	}
	return false
}

// sourceFor finds where to copy the current version of t from, for the
// Secondary dst: an imported or restored file where it came from, the
// Primary when its file is that version, or another Secondary.
func (p *planner) sourceFor(t *Track, dst *Source) (Loc, bool) {
	// A Secondary's own actions run before the copies of the next
	// Secondary: a file that one of them moves is copied from where it
	// will be, and one that it removes or replaces is not a source.
	if l, ok := p.imported[t.FileID]; ok {
		if c, ok := p.locs.now(l); ok {
			return c, true
		}
		return Loc{p.in.Primary.ID, t.Path}, true // imported in the Primary's actions, which run first
	}
	if l, ok := p.restoredFrom[t.FileID]; ok && l.Source != p.in.Primary.ID && l.Source != dst.ID {
		if c, ok := p.locs.now(l); ok {
			return c, true
		}
	}
	if f := p.primaryFiles[PrimaryKey(t.Path)]; f != nil && f.Settled && t.IsCurrent(f.Hashes) && !p.paused[t.FileID] {
		return Loc{p.in.Primary.ID, f.Path}, true
	}
	if _, ok := p.restoredFrom[t.FileID]; ok {
		return Loc{p.in.Primary.ID, t.Path}, true // restored to the Primary in this Sync
	}
	// The fastest other Secondary.
	var best Loc
	bestRank := math.MaxInt
	for _, s := range p.in.Secondaries {
		if !s.Online || s == dst || s.Rank >= bestRank {
			continue
		}
		for i := range s.Files {
			f := &s.Files[i]
			if f.Settled && !Ignored(f.Path) && t.IsCurrent(f.Hashes) {
				if c, ok := p.locs.now(Loc{s.ID, f.Path}); ok {
					best, bestRank = c, s.Rank
					break
				}
			}
		}
	}
	return best, best.Source != ""
}

// finish drops arrivals at kept paths, orders the moves and copies, and
// sets the Secondary's state.
func (sp *secPass) finish() {
	// A replacement (rules 15 and 17) is a copy over the file it
	// replaces, at the path or moved there in this pass. Any other file
	// that the pass keeps at that path (not Settled, to be read again,
	// not imported) stops it, as it stops every other arrival.
	keptBefore := maps.Clone(sp.kept)
	took := map[string]string{} // key -> the file id of the arrival there
	for _, a := range sp.arrivals {
		replacement := a.act.Op == OpCopy && (a.act.Rule == 15 || a.act.Rule == 17)
		if replacement && !keptBefore[a.key] && (took[a.key] == "" || took[a.key] == a.act.FileID) {
			took[a.key] = a.act.FileID
			sp.kept[a.key] = true
			sp.sa.copies = append(sp.sa.copies, a.act)
			continue
		}
		if replacement {
			sp.incomplete = true
			sp.note(Action{Rule: a.act.Rule, Op: OpWait, Source: sp.s.ID, Path: a.act.To, FileID: a.act.FileID,
				Reason: "a file that MediaLayer keeps is at this path"})
			continue
		}
		if sp.kept[a.key] && a.act.Op == OpCopy {
			// A file stays at this path (not Settled, not imported, to be
			// read): nothing arrives there this Sync.
			sp.incomplete = true
			sp.note(Action{Rule: a.act.Rule, Op: OpWait, Source: sp.s.ID, Path: a.act.To, FileID: a.act.FileID,
				Reason: "a file that MediaLayer keeps is at this path"})
			continue
		}
		if sp.kept[a.key] && a.act.Op == OpMove && a.act.Rule != 13 {
			sp.incomplete = true
			sp.note(Action{Rule: a.act.Rule, Op: OpWait, Source: sp.s.ID, Path: a.act.Path, FileID: a.act.FileID,
				Reason: "a file that MediaLayer keeps is at " + a.act.To})
			continue
		}
		sp.kept[a.key] = true
		took[a.key] = a.act.FileID
		if a.act.Op == OpMove {
			sp.sa.moves = append(sp.sa.moves, a.act)
		} else {
			sp.sa.copies = append(sp.sa.copies, a.act)
		}
	}
	sp.p.locs.apply(sp.s.ID, sp.sa)
	st := StateSynced
	switch {
	case sp.incomplete:
		st = StateIncomplete
	case sp.importStop:
		st = StatePaused
	case sp.waiting:
		st = StateCopying
	}
	sp.p.plan.States[sp.s.ID] = st
}

// ---- Trash: the 30-day limit and Empty Trash ----

// protected reports a Trash file that no purge removes: its File Hash is
// in the File History of a Missing or damaged track, or of a Library
// file that has not passed the Check, or this plan copies from it.
func (p *planner) protected(s *Source, tf *TrashFile) bool {
	if p.used[Loc{s.ID, tf.Path}] {
		return true
	}
	for _, t := range p.cat.Tracks {
		if (t.State != Present || !t.Verified || p.paused[t.FileID]) && t.Has(tf.Hashes) {
			return true
		}
	}
	return false
}

// undecidedAct is an action on the Primary that leaves a Library file
// undecided in this Sync: a wait, a fact to read, a pause for the user.
// A Trash copy may be the only copy that file will need.
func undecidedAct(a Action, primary string) bool {
	return a.Source == primary && a.FileID != "" && (a.Op == OpWait || a.Op == OpNeedFacts || a.Op == OpPause)
}

// thisLibrary marks each Secondary that is not this Library's folder
// (rule 2) as offline, so nothing is read from it or written to it: one
// with the .medialayer of another Library, or with none after its first
// Sync (an empty mount point, another disk with the same name).
func thisLibrary(secs []*Source, libraryID string) []*Source {
	out := make([]*Source, 0, len(secs))
	for _, s := range secs {
		if s != nil && s.Online && s.notThis == "" {
			why := notThisSecondary(s, libraryID)
			if why != "" {
				c := *s
				c.Online, c.notThis = false, why
				s = &c
			}
		}
		out = append(out, s)
	}
	return out
}

func notThisSecondary(s *Source, libraryID string) string {
	switch {
	case s.HasRepo && s.LibraryID != libraryID:
		return fmt.Sprintf("the .medialayer folder here is of a different Library (%s): not this Secondary", s.LibraryID)
	case !s.HasRepo && !s.FirstSync:
		return "this folder has no .medialayer folder of the Library: not this Secondary (a disk with the same name, or a mount point with nothing on it?)"
	}
	return ""
}

func (p *planner) purgeTrash(s *Source) {
	if s == nil || !s.Online || !s.Writable || s.ListErr != nil || !s.Complete {
		return
	}
	if !s.ClockOK {
		return
	}
	var newest time.Time
	for _, tf := range s.Trash {
		if tf.TrashedAt.After(newest) {
			newest = tf.TrashedAt
		}
	}
	if p.in.Now.Before(newest) {
		return // the clock went back: keep everything
	}
	for i := range s.Trash {
		tf := &s.Trash[i]
		if p.protected(s, tf) {
			continue
		}
		why := ""
		if p.in.Now.Sub(tf.TrashedAt) >= TrashDays*24*time.Hour {
			why = "30 days in the Trash"
		} else if emptiedBefore(p.cat, tf) {
			why = "Empty Trash"
		}
		if why != "" {
			p.purges = append(p.purges, Action{Rule: 4, Op: OpPurge, Source: s.ID, Path: tf.Path, Reason: why})
		}
	}
}

// emptiedBefore reports a Trash file that "Empty Trash" removed: each
// entry of the Deletions Log that has its File Hash was emptied after
// MediaLayer moved the file to the Trash, and there is one at least.
func emptiedBefore(c *Catalog, tf *TrashFile) bool {
	n := 0
	for _, d := range c.Deletions {
		if !d.Has(tf.Hashes) {
			continue
		}
		if d.EmptiedAt.IsZero() || !tf.TrashedAt.Before(d.EmptiedAt) {
			return false
		}
		n++
	}
	return n > 0
}

// trashStamp is the format of <time> in .medialayer/trash/<time>/.
const trashStamp = "20060102T150405Z"

// TrashPath is where a file at rel goes in the Trash, for a move at now;
// id makes the folder unique.
func TrashPath(now time.Time, id, rel string) string {
	return ".medialayer/trash/" + now.UTC().Format(trashStamp) + "-" + strings.ToLower(id) + "/" + rel
}

// ParseTrashPath reads a Trash path back: the time and the Relative
// Path. ok is false for a path that is not in a Trash folder.
func ParseTrashPath(p string) (at time.Time, rel string, ok bool) {
	rest, found := strings.CutPrefix(p, ".medialayer/trash/")
	if !found {
		return time.Time{}, "", false
	}
	dir, rel, found := strings.Cut(rest, "/")
	if !found || len(dir) < len(trashStamp) {
		return time.Time{}, "", false
	}
	at, err := time.Parse(trashStamp, dir[:len(trashStamp)])
	if err != nil {
		return time.Time{}, "", false
	}
	return at, rel, true
}

// locs follows the files of the listings through the planned actions of
// each Secondary, in the order the executor does them: the Trash, then
// the moves (all at once, as the executor swaps through temporary
// names), then the copies (each over what is at its path).
type locs struct {
	where   map[Loc]Loc  // a listed file -> where it is now; the zero Loc when it is gone
	at      map[Loc]Loc  // a place -> the listed file there now
	vacated map[Loc]bool // places whose listed file left
}

func newLocs() locs {
	return locs{where: map[Loc]Loc{}, at: map[Loc]Loc{}, vacated: map[Loc]bool{}}
}

// now is where the listed file l is after the actions planned so far.
func (l locs) now(o Loc) (Loc, bool) {
	if c, ok := l.where[o]; ok {
		return c, c != Loc{}
	}
	return o, true
}

func (l locs) occupant(d Loc) (Loc, bool) {
	if o, ok := l.at[d]; ok {
		return o, true
	}
	if l.vacated[d] {
		return Loc{}, false
	}
	return d, true
}

func (l locs) remove(d Loc) {
	if o, ok := l.occupant(d); ok {
		l.where[o] = Loc{}
	}
	delete(l.at, d)
	l.vacated[d] = true
}

func (l locs) apply(src string, sa *secActions) {
	for _, a := range sa.trash {
		l.remove(Loc{src, a.Path})
	}
	type mv struct {
		o  Loc
		ok bool
		to Loc
	}
	var ms []mv
	for _, a := range sa.moves {
		o, ok := l.occupant(Loc{src, a.Path})
		ms = append(ms, mv{o, ok, Loc{src, a.To}})
	}
	for _, a := range sa.moves {
		from := Loc{src, a.Path}
		delete(l.at, from)
		l.vacated[from] = true
	}
	for _, m := range ms {
		l.remove(m.to)
		if m.ok {
			l.at[m.to] = m.o
			l.where[m.o] = m.to
			delete(l.vacated, m.to)
		}
	}
	for _, a := range sa.copies {
		l.remove(Loc{src, a.To})
	}
}
