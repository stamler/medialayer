package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/walk"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/library"
)

// Secondaries are other folders, on the same cloud or another one, that
// hold a full copy of the library. Changes flow one way: the primary is
// the truth, and each sync makes every secondary match it.
//
//   - A file removed from the primary is moved to the secondary's
//     .medialayer/trash/<time>/ folder, which is emptied after 30 days.
//   - A file that differs on the secondary, because it changed on the
//     primary or was edited on the secondary directly, is moved to trash
//     before the primary's copy replaces it.
//   - If the removals and replacements on a secondary over the last 24
//     hours would pass the day's limit, the smaller of 5% of the
//     library's files and 30 files, the sync pauses and asks before
//     changing anything. A replacement whose audio is the same on both
//     sides (a tag edit) doesn't count.
//   - The secondary gets the primary's repo.json, snapshot and art packs,
//     so it can open the library on its own and knows which cloud is the
//     primary. A secondary whose repo.json names a newer generation, or a
//     different library, is never written to.

const (
	trashDir   = repoDir + "/trash"
	trashStamp = "20060102T150405Z"
	trashKeep  = 30 * 24 * time.Hour
	// massChangePercent is the share of the library's files, and
	// massChangeMax the number of files, that may be removed or replaced
	// on a secondary in massWindow without asking. The smaller wins.
	massChangePercent = 5
	massChangeMax     = 30
	massWindow        = 24 * time.Hour
)

// source is a secondary in settings.json.
type source struct {
	ID     string `json:"id"`
	Remote string `json:"remote"` // rclone remote in the core's config; "" for a local folder
	Folder string `json:"folder"` // on the remote, or an absolute local path
	// Written is set once a sync has written the secondary's member.json
	// (or found it, or this library's repo.json, there). From then on a
	// missing folder is never taken for an empty one to fill again.
	Written bool `json:"written,omitempty"`
	// Adopt is set for a folder added as a source, until its first sync
	// that leaves it synced: the folder may hold music already, so that
	// sync changes nothing on it, and imports nothing from it, until the
	// user has seen what it would do and said yes (adoptReview, then
	// adoptApproved).
	Adopt string `json:"adopt,omitempty"`
	// AdoptSkip are the kinds of change (ListRename, ...) the user left
	// out when applying an added folder's changes (ApproveChangesExcept):
	// the next sync does the rest, then the folder is reviewed again.
	AdoptSkip []string `json:"adopt_skip,omitempty"`
}

// States of a source's Adopt.
const (
	adoptReview   = "review"
	adoptApproved = "approved"
)

// sourceType is the rclone backend, such as "drive", or "local".
func (s source) sourceType() string {
	if s.Remote == "" {
		return "local"
	}
	return config.GetValue(s.Remote, "type")
}

// mirrorState is a secondary's last sync, kept for this session.
type mirrorState struct {
	state                     string // MirrorSyncing, MirrorSynced, MirrorPaused or MirrorError
	copies, replaces, deletes int    // pending when paused, else done in the last sync
	tagOnly                   int    // of replaces, those only retagged
	moves, imports            int    // of the same: renames on the folder's own server, and files imported from it
	notImported               int    // files kept on it that are not imported (not music, or not decoding)
	restores                  int    // files restored from it to the primary
	changes                   []PendingChange
	plan                      int // counts reportPlan's lists, so a card can tell they changed
	recent                    int // when paused: changes counted in the last day before this sync
	limit                     int // when paused: the most changes a day allows; -1 when any change asks
	err                       string
	activity                  string // when syncing: Activity*, what it waits for
	synced                    time.Time
	version                   int // the index version the last good sync copied
	// pending identifies the removals and replacements a pause is for;
	// approved is the one the user allowed, for the next sync only.
	pending, approved string
	// pauseKind is what the pause waits for (pauseLibrary, ...): the
	// user's yes is for that only.
	pauseKind string
	// wasSynced, while syncing: it was synced when the Sync began and the
	// Sync hasn't changed it, so streams go on reading it (readable).
	wasSynced bool
}

// holds returns the index version a secondary holds every file of, if
// known: the version its last good sync copied, while it is synced. The
// app's Clouds column counts it while that is the index's version. (A
// sync copying to it makes it syncing until it ends.)
func (m *mirrorState) holds() (int, bool) {
	if m == nil || m.version == 0 || m.state != MirrorSynced {
		return 0, false
	}
	return m.version, true
}

// readable is holds for streams, which may also read a secondary that is
// syncing, if it was synced when the Sync began and nothing on it has
// changed since: a Sync can read files for 20 minutes before it changes
// any.
func (m *mirrorState) readable() (int, bool) {
	if m != nil && m.version != 0 && m.state == MirrorSyncing && m.wasSynced {
		return m.version, true
	}
	return m.holds()
}

// States of a secondary, as SourceStatus reports them.
const (
	MirrorSyncing = "syncing"
	MirrorSynced  = "synced"
	MirrorPaused  = "paused" // waiting for ApproveChanges
	MirrorError   = "error"
	MirrorOffline = "offline" // its disk isn't connected; synced when it is
)

// errOffline: a secondary on a disk that isn't connected.
var errOffline = errors.New("its disk isn't connected")

// volumesDir is where macOS mounts disks other than the startup disk.
var volumesDir = "/Volumes"

// diskOffline reports whether a local folder is on a disk under
// /Volumes that isn't mounted now. An unmounted disk's folder would
// otherwise be a folder on the startup disk (where /Volumes/<name> can't
// be made), or on another disk that took the same name.
func diskOffline(folder string) bool {
	rel, ok := strings.CutPrefix(filepath.Clean(folder), volumesDir+string(filepath.Separator))
	if !ok {
		return false
	}
	name, _, _ := strings.Cut(rel, string(filepath.Separator))
	disk := filepath.Join(volumesDir, name)
	if st, err := os.Lstat(disk); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return false // the startup disk's own link (/Volumes/Macintosh HD), or one the user made
	}
	return !isMountPoint(disk)
}

// What a syncing secondary waits for once a sync ends, as SourceStatus
// reports it ("" for anything else).
const (
	ActivitySettling = "settling" // files changed in the last minutes, read once they settle
	ActivityChecking = "checking" // files still to read for their hashes, in the next sync
)

// SourceStatus is one of the library's folders, primary first.
type SourceStatus struct {
	ID       string `json:"id"`
	Type     string `json:"type"`   // rclone backend: "drive", "local", ...
	Remote   string `json:"remote"` // "" for a local folder
	Folder   string `json:"folder"`
	Primary  bool   `json:"primary"`
	State    string `json:"state,omitempty"`
	Copies   int    `json:"copies"`
	Replaces int    `json:"replaces"`
	Deletes  int    `json:"deletes"`
	// TagOnly is how many of Replaces are tag edits, with the same audio
	// on both sides. They don't count toward the day's limit.
	TagOnly int `json:"tag_only,omitempty"`
	// Moves are files renamed into place on the folder's own server
	// (nothing uploaded), and Imports files copied from it into the
	// library, which it lacked.
	Moves   int `json:"moves,omitempty"`
	Imports int `json:"imports,omitempty"`
	// NotImported are files on it that stay there and are not imported:
	// not music, or audio that doesn't decode.
	NotImported int `json:"not_imported,omitempty"`
	// Restores are Library files missing from the primary that are
	// copied back to it from this folder.
	Restores int `json:"restores,omitempty"`
	// Plan names the lists PendingChanges gives: it changes with each
	// sync's plan.
	Plan int `json:"plan,omitempty"`
	// Recent, when paused, is how many removals and replacements were made
	// in the last 24 hours before this sync, and Limit the most the day
	// allows without asking.
	Recent int    `json:"recent,omitempty"`
	Limit  *int   `json:"limit,omitempty"`
	Error  string `json:"error,omitempty"`
	// Activity, when State is syncing, is what the secondary waits for
	// since the last sync ended: ActivitySettling or ActivityChecking.
	Activity string    `json:"activity,omitempty"`
	Synced   time.Time `json:"synced,omitzero"`
	// Version is the index version the secondary holds every file of
	// (mirrorState.holds), if known. The app compares it with the index it
	// reads to tell whether the secondary holds every track it lists.
	Version int `json:"version,omitempty"`
	// CaseBlind is set for a secondary whose paths sync matches ignoring
	// case, so paths that differ only by case are not kept there.
	CaseBlind bool `json:"case_blind,omitempty"`
	// Playing are the files among the last few streamed that were read
	// from this source, so the app can mark the one the playing track
	// comes from.
	Playing []string `json:"playing,omitempty"`
	// LatencyMS and KBPS are how fast it was lately: the time to a read's
	// first bytes, and kilobits a second; 0 until measured.
	LatencyMS int64 `json:"latency_ms,omitempty"`
	KBPS      int64 `json:"kbps,omitempty"`
	// Stopped is set while the user has it stopped (SetStopped).
	Stopped bool `json:"stopped,omitempty"`
	// Choose is set while the card is an added folder's review: its
	// changes can be applied in part, by kind (ApproveChangesExcept).
	Choose bool `json:"choose,omitempty"`
}

// sourcesLocked lists the primary and the secondaries. The caller holds
// c.mu.
func (c *Core) sourcesLocked() []SourceStatus {
	if c.settings.Folder == "" {
		return nil
	}
	pr := c.primaryRemote()
	if pr == localPrimary {
		pr = ""
	}
	out := []SourceStatus{{
		ID: c.primaryID(), Type: source{Remote: pr}.sourceType(), Remote: pr, Folder: c.settings.Folder, Primary: true,
	}}
	if m := c.mirrors[c.primaryID()]; m != nil && (m.state == MirrorPaused || m.state == MirrorError) {
		// A pause or stop of the whole Library (libsync.go, reportPlan).
		out[0].State, out[0].Error = m.state, m.err
	}
	for _, s := range c.settings.Secondaries {
		st := SourceStatus{ID: s.ID, Type: s.sourceType(), Remote: s.Remote, Folder: s.Folder,
			CaseBlind: s.caseBlind()}
		if m := c.mirrors[s.ID]; m != nil {
			st.State, st.Error, st.Synced = m.state, m.err, m.synced
			if m.state == MirrorSyncing {
				st.Activity = m.activity
			}
			if v, ok := m.holds(); ok {
				st.Version = v
			}
			st.Copies, st.Replaces, st.Deletes, st.TagOnly = m.copies, m.replaces, m.deletes, m.tagOnly
			st.Moves, st.Imports, st.NotImported, st.Restores, st.Plan = m.moves, m.imports, m.notImported, m.restores, m.plan
			st.Choose = m.state == MirrorPaused && m.pauseKind == pauseReview && s.Adopt == adoptReview
			if m.state == MirrorPaused && m.limit >= 0 {
				limit := m.limit
				st.Recent, st.Limit = m.recent, &limit
			}
		}
		out = append(out, st)
	}
	for i := range out {
		st := &out[i]
		st.Stopped = c.settings.Stopped[st.ID]
		if c.stream != nil {
			st.Playing = c.stream.playing(st.ID)
			v := c.stream.speedOf(st.ID)
			st.LatencyMS, st.KBPS = int64(math.Ceil(v.latency.Seconds()*1000)), int64(v.rate*8/1000)
		}
	}
	return out
}

// overlaps reports whether two folders on one remote are the same or one
// holds the other.
func overlaps(a, b string) bool {
	a, b = strings.Trim(a, "/"), strings.Trim(b, "/")
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// checkLocalFolder refuses local folders that can't be a secondary: the
// top of a disk, the home folder, and folders a cloud app syncs (such as
// Google Drive for desktop), which might hold the primary.
func checkLocalFolder(folder string) error {
	if real, err := filepath.EvalSymlinks(folder); err == nil {
		folder = real
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(folder), "/"), "/")
	if folder == "/" || (len(parts) <= 2 && parts[0] == "Volumes") {
		return errors.New("pick a folder on the disk, not the top of it")
	}
	if len(parts) >= 2 && parts[0] == "Volumes" && strings.HasPrefix(parts[1], "GoogleDrive") {
		return errors.New("this folder is synced by a cloud app; add that cloud's folder directly instead")
	}
	if home, err := os.UserHomeDir(); err == nil {
		if folder == home {
			return errors.New("pick a folder inside your home folder, not the home folder itself")
		}
		if cloud := filepath.Join(home, "Library", "CloudStorage"); folder == cloud || strings.HasPrefix(folder, cloud+"/") {
			return errors.New("this folder is synced by a cloud app; add that cloud's folder directly instead")
		}
	}
	return nil
}

// AddSecondary adds a folder as a secondary and starts a sync, which
// copies the library to it. remote is a connected rclone remote, or ""
// for a local folder (an absolute path). The folder may hold music
// already: its first sync waits for the user's yes before it changes
// anything there or imports anything from it (source.Adopt).
func (c *Core) AddSecondary(remote, folder string) error {
	if remote == "" {
		folder = filepath.Clean(folder)
		if !filepath.IsAbs(folder) {
			return errors.New("a local folder needs an absolute path")
		}
		if err := checkLocalFolder(folder); err != nil {
			return err
		}
	} else {
		folder = strings.Trim(folder, "/")
		if folder == "" {
			return errors.New("pick a folder, not the top of the drive")
		}
		for _, part := range strings.Split(folder, "/") {
			if part == "" || part == "." || part == ".." {
				return fmt.Errorf("%q is not a folder path", folder)
			}
		}
		if config.GetValue(remote, "type") == "" {
			return fmt.Errorf("%s is not connected", remote)
		}
	}
	c.mu.Lock()
	if c.settings.Folder == "" {
		c.mu.Unlock()
		return errors.New("pick the library's primary folder first")
	}
	if c.jobDone != nil {
		c.mu.Unlock()
		return errors.New("the library is syncing; wait for it to finish")
	}
	if pr := c.primaryRemote(); (remote == pr || (remote == "" && pr == localPrimary)) && overlaps(folder, c.settings.Folder) {
		c.mu.Unlock()
		return errors.New("a secondary can't be the primary folder, or inside it, or hold it")
	}
	for _, s := range c.settings.Secondaries {
		if s.Remote == remote && overlaps(folder, s.Folder) {
			c.mu.Unlock()
			return fmt.Errorf("%s is already a secondary, or overlaps one", folder)
		}
	}
	added := source{ID: index.NewID(), Remote: remote, Folder: folder, Adopt: adoptReview}
	c.settings.Secondaries = append(c.settings.Secondaries, added)
	if err := c.saveSettings(); err != nil {
		c.settings.Secondaries = c.settings.Secondaries[:len(c.settings.Secondaries)-1]
		c.mu.Unlock()
		return err
	}
	c.logActivity(ActivityUser, "You added "+c.sourceLabelLocked(added.ID)+" as a source")
	c.mu.Unlock()
	return c.StartSync()
}

// RemoveSecondary stops syncing to a secondary. Its files stay where they
// are.
func (c *Core) RemoveSecondary(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobDone != nil {
		return errors.New("the library is syncing; wait for it to finish")
	}
	for i, s := range c.settings.Secondaries {
		if s.ID == id {
			name := c.sourceLabelLocked(id)
			old := c.settings.Secondaries
			c.settings.Secondaries = append(append([]source(nil), old[:i]...), old[i+1:]...)
			stopped := c.settings.Stopped
			c.settings.Stopped = maps.Clone(stopped)
			delete(c.settings.Stopped, id)
			if err := c.saveSettings(); err != nil {
				c.settings.Secondaries, c.settings.Stopped = old, stopped
				return err
			}
			c.logActivity(ActivityUser, "You removed "+name+" as a source; its files stay where they are")
			delete(c.mirrors, id)
			return nil
		}
	}
	return fmt.Errorf("no secondary %s", id)
}

// PendingChange is one file in the last sync's plan for a source: what
// a paused source's approval card counts.
type PendingChange struct {
	List   string `json:"list"` // List*
	Path   string `json:"path,omitempty"`
	To     string `json:"to,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Lists of PendingChange.
const (
	ListImport      = "import"       // copied from the source into the library, Path there to To
	ListRename      = "rename"       // renamed on the source's own storage, Path to To
	ListCopy        = "copy"         // copied to the source at To, where it has nothing
	ListReplace     = "replace"      // the file at Path replaced, the old one kept in its trash
	ListTrash       = "trash"        // moved to its trash
	ListNotImported = "not imported" // kept where it is, not imported: Reason says why
	ListRestore     = "restore"      // copied from the source back to the primary, Path there to To
)

// PendingChanges is the last sync's plan for a source, file by file,
// and the plan it is (SourceStatus.Plan).
func (c *Core) PendingChanges(id string) ([]PendingChange, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.mirrors[id]
	if m == nil {
		return nil, 0, fmt.Errorf("no sync of %s yet", id)
	}
	return append([]PendingChange{}, m.changes...), m.plan, nil
}

// ApproveChanges lets a paused secondary go ahead with the removals and
// replacements it paused for, and starts a sync. During a sync the yes
// is kept for the next one, which starts when this one ends: the pause
// it answers is the one the last sync showed, which the running sync
// doesn't change until it ends.
func (c *Core) ApproveChanges(id string) error { return c.ApproveChangesExcept(id, nil) }

// ApproveChangesExcept is ApproveChanges for an added folder's review
// that leaves out the kinds of change in skip (ListRename, ListCopy,
// ListReplace, ListTrash, ListImport): the sync does the rest, and the
// card then shows what was left out.
func (c *Core) ApproveChangesExcept(id string, skip []string) error {
	skip, err := checkAdoptSkip(skip)
	if err != nil {
		return err
	}
	c.mu.Lock()
	m := c.mirrors[id]
	var adopt *source
	for i := range c.settings.Secondaries {
		if s := &c.settings.Secondaries[i]; s.ID == id && s.Adopt == adoptReview {
			adopt = s
		}
	}
	switch {
	case m == nil || m.state != MirrorPaused:
		c.mu.Unlock()
		return errors.New("that folder isn't waiting for approval")
	case len(skip) > 0 && (m.pauseKind != pauseReview || adopt == nil):
		c.mu.Unlock()
		return errors.New("only an added folder's changes can be applied in part")
	case len(skip) == len(adoptKinds):
		c.mu.Unlock()
		return errors.New("pick at least one kind of change to apply")
	}
	m.approved = m.pending
	// The card goes: the yes is taken, and a sync goes ahead with it.
	m.state, m.err, m.activity = MirrorSyncing, "", ""
	// The yes is for what the pause showed, and only that: another pause
	// behind it is shown next.
	switch m.pauseKind {
	case pauseLibrary:
		c.approvedPause = m.pending // that pause only, once
		c.keepRequestsLocked()
	case pauseImports:
		if c.settings.ImportsYes == nil {
			c.settings.ImportsYes = map[string]time.Time{}
		}
		c.settings.ImportsYes[id] = time.Now().UTC()
	case pauseReview:
		if c.settings.ReviewFirst == id {
			c.settings.ReviewFirst = ""
		}
		for i := range c.settings.Secondaries {
			if s := &c.settings.Secondaries[i]; s.ID == id && s.Adopt == adoptReview {
				s.Adopt, s.AdoptSkip = adoptApproved, skip
			}
		}
	}
	if m.pauseKind == pauseImports || m.pauseKind == pauseReview {
		if err := c.saveSettings(); err != nil {
			c.mu.Unlock()
			return err
		}
	}
	c.logActivity(ActivityUser, "You approved the changes to "+c.sourceLabelLocked(id))
	defer c.mu.Unlock()
	switch {
	case c.jobDone != nil:
		c.approvedDuring = true // the running job starts a sync when it ends
		return nil
	case c.closed:
		return nil
	}
	return c.startJobLocked(c.sync)
}

func (c *Core) setMirror(id string, update func(m *mirrorState)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mirrors == nil {
		c.mirrors = map[string]*mirrorState{}
	}
	m := c.mirrors[id]
	if m == nil {
		m = &mirrorState{}
		c.mirrors[id] = m
	}
	update(m)
}

// dropSecondaries forgets the secondaries; their files stay.
func (c *Core) dropSecondaries() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.settings.Secondaries) == 0 {
		return nil
	}
	fs.Logf(nil, "the primary has no repo.json any more; secondaries need adding again")
	c.notice = "The primary folder had lost its .medialayer, so its secondaries were set aside. Add them again to keep copying to them."
	c.logActivity(ActivityNotice, c.notice)
	c.settings.Secondaries, c.mirrors = nil, nil
	return c.saveSettings()
}

// openSource opens a secondary's folder. It is a variable for tests.
var openSource = func(ctx context.Context, s source) (fs.Fs, error) {
	if s.Remote == "" || s.Remote == localPrimary {
		return fs.NewFs(ctx, s.Folder)
	}
	switch s.sourceType() {
	case protonType:
		return openProton(ctx, s.Remote, s.Folder)
	case smbType:
		return openSMB(ctx, s.Remote, s.Folder)
	}
	return fs.NewFs(ctx, s.Remote+":"+s.Folder)
}

// caseBlind reports whether a secondary's paths are matched ignoring
// case: on local disks, which may be case-blind, on Proton Drive, which
// isn't known to tell names apart by case alone, and on SMB shares
// unless the remote says the server is case-sensitive (rclone's
// case_insensitive option, true by default, as on macOS and Windows).
func (s source) caseBlind() bool {
	switch s.sourceType() {
	case protonType:
		return true
	case smbType:
		return config.GetValue(s.Remote, "case_insensitive") != "false"
	}
	return s.Remote == ""
}

// pathRules is what the Source can hold and how it compares names, for
// the path model of docs/library-spec.md (Part 1, statements 6 and 7).
// An SMB share refuses Windows' reserved characters and a trailing dot
// or space whatever the server, as Samba maps or refuses them, and
// ignores case unless the remote says the server doesn't.
func (s source) pathRules() library.PathRules {
	var r library.PathRules
	switch s.sourceType() {
	case smbType:
		r = library.SMBRules
	case protonType:
		r = library.ProtonRules
	case "drive":
		r = library.DriveRules
	default:
		r = library.LocalRules
		if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
			r = library.PosixRules
		}
	}
	r.CaseInsensitive = s.caseBlind()
	return r
}

// listing is a library folder's files outside .medialayer, by path.
type listing struct {
	files map[string]fs.Object
	// extra are further files with a name already in files: Drive allows
	// several files of one name in a folder.
	extra []fs.Object
	dupes map[string]bool // paths with extra files
	// nested is set when the folder holds a .medialayer below its top: a
	// library inside it, or a folder that holds the primary. probes are
	// the probe files seen in those.
	nested bool
	probes map[string][]string // file name -> paths
	// ownProbes are the probe files in the folder's own .medialayer.
	ownProbes map[string]bool
	// partials are rclone's partial uploads (see library.PartialUpload), which
	// files leaves out.
	partials []fs.Object
}

func newListing() *listing {
	return &listing{files: map[string]fs.Object{}, dupes: map[string]bool{}, probes: map[string][]string{},
		ownProbes: map[string]bool{}}
}

// add files one listed object.
func (l *listing) add(o fs.Object) {
	r := o.Remote()
	if strings.HasPrefix(r, repoDir+"/") {
		if name, ok := strings.CutPrefix(r, repoDir+"/probe/"); ok && !strings.Contains(name, "/") {
			l.ownProbes[name] = true
		}
		return
	}
	parts := strings.Split(r, "/")
	for i, part := range parts {
		if part == repoDir {
			l.nested = true
			if i+2 < len(parts) && parts[i+1] == "probe" {
				name := parts[len(parts)-1]
				l.probes[name] = append(l.probes[name], r)
			}
			return
		}
		if library.SystemName(part) {
			return
		}
	}
	// Only backends that write in place (SMB, local disks) get partial
	// uploads; on Drive or Proton such a name is a real file. One left by
	// a copy cut short is neither copied, trashed nor counted toward the
	// daily limit, and a secondary's sync removes it.
	if library.PartialUpload(parts[len(parts)-1]) && o.Fs().Features().PartialUploads {
		l.partials = append(l.partials, o)
		return
	}
	if _, ok := l.files[r]; ok {
		l.dupes[r] = true
		l.extra = append(l.extra, o)
		return
	}
	l.files[r] = o
}

// listLibrary lists a library folder. A missing folder is empty when
// missingOK, as for a secondary not yet written to, and an error
// otherwise.
var listLibrary = func(ctx context.Context, f fs.Fs, missingOK bool) (*listing, error) {
	l := newListing()
	start := time.Now()
	// Check first, as walk logs a missing folder as an error.
	if _, err := f.List(ctx, ""); errors.Is(err, fs.ErrorDirNotFound) {
		if missingOK {
			return l, nil
		}
		return nil, err
	}
	err := walk.ListR(ctx, f, "", true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			if o, ok := e.(fs.Object); ok {
				l.add(o)
			}
		}
		return nil
	})
	if err == nil {
		fs.Logf(f, "listed %d files in %s", len(l.files), time.Since(start).Round(100*time.Millisecond))
	}
	return l, err
}

// putBytes writes a small file to f.
func putBytes(ctx context.Context, f fs.Fs, remote string, b []byte) error {
	return putBytesAt(ctx, f, remote, b, time.Now())
}

// putBytesAt writes a small file to f with modification time t.
func putBytesAt(ctx context.Context, f fs.Fs, remote string, b []byte, t time.Time) error {
	return noPanic(ctx, "write "+remote, func() error {
		return putWhole(ctx, f, remote, bytes.NewReader(b), int64(len(b)), t)
	})
}

// probeTime is the modification time a probe is written with on SMB, to
// see what the server's disk keeps of it: an odd second, so a disk that
// keeps times to 2 seconds shows it, with a fraction that every coarser
// precision rounds away, and long ago, so a server that ignores the time
// it is given (and keeps the time of the write) shows that too.
var probeTime = time.Date(2020, 1, 1, 0, 0, 1, 123_456_789, time.UTC)

// precisionSeen is the modify window to compare times on a folder with,
// from the time a file was given (set) and the time the folder then
// lists for it (got). 0 means the backend's own precision serves.
// rclone's SMB backend says it keeps milliseconds whatever the server's
// disk keeps, so on a disk that keeps seconds (HFS+) or 2 seconds (FAT)
// every copied file would look changed on the next sync, with no hash to
// settle it, and each would be replaced.
func precisionSeen(set, got time.Time) time.Duration {
	d := got.Sub(set)
	if d < 0 {
		d = -d
	}
	// A disk that rounds up lands nearer than its step (2-second FAT
	// rounding 1.12 s up to 2 s is 0.88 s off), so a gap over half a step
	// takes the next step: never too fine, at worst one step loose.
	steps := []time.Duration{time.Millisecond, 10 * time.Millisecond, 100 * time.Millisecond, time.Second, 2 * time.Second}
	for i, w := range steps {
		if d < w {
			if 2*d >= w && i+1 < len(steps) {
				w = steps[i+1]
			}
			if w == time.Millisecond {
				return 0
			}
			return w
		}
	}
	return fs.ModTimeNotSupported // the time given wasn't kept
}

// putWhole writes in (size bytes) to remote on f, so that a write cut
// short leaves the old file whole. Drive and Proton create a file only
// once all of it has arrived. Backends that write in place (SMB, local
// disks) say PartialUploads: there the file is written under a
// temporary name beside it and renamed over it, as rclone's own copies
// do, since a cut write in place would leave repo.json or member.json
// truncated, or removed.
func putWhole(ctx context.Context, f fs.Fs, remote string, in io.Reader, size int64, modTime time.Time) error {
	feat := f.Features()
	if !feat.PartialUploads || feat.Move == nil {
		_, err := operations.RcatSize(ctx, f, remote, io.NopCloser(in), size, modTime, nil)
		return err
	}
	tmp := partialName(remote)
	// Clean up even when ctx was cancelled, which may be why the write
	// failed.
	cleanup := context.WithoutCancel(ctx)
	o, err := operations.RcatSize(ctx, f, tmp, io.NopCloser(in), size, modTime, nil)
	if err != nil {
		if o, e := f.NewObject(cleanup, tmp); e == nil {
			_ = o.Remove(cleanup)
		}
		return err
	}
	if _, err := feat.Move(ctx, o, remote); err != nil {
		// A server that enforces share modes (Windows) refuses to rename
		// over a file another device has open, as when it reads a lease
		// claim or repo.json, where writing in place was allowed. Write
		// in place then, as before, from the temporary file's contents.
		fs.Debugf(f, "rename %s into place: %v; writing it in place", tmp, err)
		rc, oerr := o.Open(ctx)
		if oerr != nil {
			_ = o.Remove(cleanup)
			return fmt.Errorf("rename %s into place: %w", tmp, err)
		}
		// As before this function, a write in place that is cut short
		// removes the file.
		_, werr := operations.RcatSize(ctx, f, remote, rc, size, modTime, nil)
		_ = rc.Close()
		_ = o.Remove(cleanup)
		if werr != nil {
			return fmt.Errorf("write %s: %w", remote, werr)
		}
	}
	return nil
}

// partialName is the temporary name putWhole writes remote under: the
// same every time, so one left by a crash is written over by the next
// try rather than piling up, and in the form rclone gives its own
// partial uploads (name.<8 hex>.partial).
func partialName(remote string) string {
	return fmt.Sprintf("%s.%08x.partial", remote, crc32.ChecksumIEEE([]byte(remote)))
}

// target is a secondary that passed the checks before syncing.
type target struct {
	s         source
	dst       fs.Fs
	have      *listing
	probe     string // its probe file, under .medialayer/probe/
	versionID string // the id of the index version it is sent
	// window, when not 0, is the modify window to compare times with on
	// this folder, measured from its probe (see precisionSeen).
	window time.Duration
	// newProbe is set when this sync wrote the probe for the first time,
	// so a listing of the primary made before it can't show it.
	newProbe bool
	member   memberRecord // the folder's member.json, if any
	theirs   *repoRecord  // the folder's repo.json, if any
}

// mirrorAll brings every secondary up to date with the primary f. A
// secondary that fails or pauses doesn't stop the others; its status
// says what happened.
//
// A probe file written to each secondary makes sure it is not the
// primary, nor inside it, however it was reached (another sign-in to the
// same account, a shortcut, a local path): it must not be readable at the
// same path in the primary, nor seen anywhere in the primary's listing. A
// secondary that holds the primary is refused for the .medialayer inside
// it. Nothing is written to the primary, which may be full. Probes are
// kept and rewritten in place, one per device and folder, so Drive's own
// trash doesn't fill with them.
func (c *Core) mirrorAll(ctx context.Context, f fs.Fs) error {
	c.mu.Lock()
	secs := append([]source(nil), c.settings.Secondaries...)
	c.mu.Unlock()
	defer c.markUnplugged(secs)
	c.mu.Lock()
	listed := c.settings.ListedMembers
	device := c.settings.DeviceID
	c.mu.Unlock()
	var repo *repoRecord
	var err error
	if len(secs) == 0 && !listed {
		// Members other devices may have listed are left as they are.
		if repo, err = readRepo(ctx, f); err != nil {
			return err
		}
		if repo == nil {
			return errors.New("the primary has no repo.json yet")
		}
		if c.healPrimaryFolder(repo) {
			if err := c.writeRepo(ctx, f, repo); err != nil && !isFull(err) {
				return err
			}
		}
	} else if repo, err = c.updateMembers(ctx, f, secs); err != nil {
		return fmt.Errorf("update the library's members: %w", err)
	}
	if listed != (len(secs) > 0) {
		c.mu.Lock()
		c.settings.ListedMembers = len(secs) > 0
		err := c.saveSettings()
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
	run := index.NewID()

	fail := func(s source, err error) {
		fs.Errorf(nil, "secondary %s: %v", s.Folder, err)
		if isFull(err) {
			err = fmt.Errorf("this cloud is full, so the copy here can't be kept up to date (%w)", err)
		}
		if errors.Is(err, errOffline) {
			c.setMirror(s.ID, func(m *mirrorState) {
				*m = mirrorState{state: MirrorOffline, err: err.Error(), synced: m.synced, version: m.version}
			})
			return
		}
		c.setMirror(s.ID, func(m *mirrorState) { m.state, m.err, m.approved = MirrorError, err.Error(), "" })
	}
	var targets []target
	for _, s := range secs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.stopped(s.ID) {
			continue // as it was left, until it is turned back on
		}
		t, err := c.check(ctx, f, s, repo, device, run)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, errLeaseLost) || errors.Is(err, errSwitchFinished) || errors.Is(err, errSwitchFailed) {
				return err
			}
			fail(s, err)
			continue
		}
		targets = append(targets, t)
	}
	// The indexer's listing of the primary serves, if it is recent
	// (listingFresh), unless a probe was written for the first time
	// since: a secondary inside the primary shows up only in a listing
	// that has its probe. (A probe already there is listed, and its new
	// content is read from the primary.) A folder moved into the primary
	// after the listing is missed, as one moved during the copying always
	// was; the next sync's listing catches it.
	src := c.takeListing(f)
	for _, t := range targets {
		if t.newProbe {
			src = nil
		}
	}
	if src == nil {
		if src, err = listLibrary(ctx, f, false); err != nil {
			return fmt.Errorf("list %s: %w", f.Root(), err)
		}
	}
	// Secondaries get the local index's current version, which the
	// primary may not hold yet (when it is full, say).
	db := c.currentDB()
	version, err := metaInt(db, "version")
	if err != nil {
		return err
	}
	versionID, err := db.Meta("version_id")
	if err != nil {
		return err
	}
	snap := c.localSnapshot(version)
	if version == 0 || fileSize(snap) < 0 {
		return errors.New("the index has no saved version yet")
	}
	var good []target
	for _, t := range targets {
		t.versionID = versionID
		if err := ctx.Err(); err != nil {
			return err
		}
		// Every copy of its probe, as an old one may sit elsewhere in the
		// primary too.
		var inside error
		for _, p := range src.probes[path.Base(t.probe)] {
			b, err := readSmall(ctx, f, p)
			if err != nil && !absent(err) {
				inside = err
				break
			}
			if err == nil && string(b) == run {
				inside = errors.New("this folder is inside the primary; pick one outside it")
				break
			}
		}
		if inside != nil {
			fail(t.s, inside)
			continue
		}
		c.setMirror(t.s.ID, func(m *mirrorState) {
			if m.state == MirrorPaused {
				// The pause the last sync showed stays until this one
				// ends, and can be approved meanwhile (ApproveChanges).
				return
			}
			m.wasSynced = m.state == MirrorSynced || m.state == MirrorSyncing && m.wasSynced
			m.state, m.err, m.activity = MirrorSyncing, "", ""
		})
		good = append(good, t)
	}
	return c.syncSources(ctx, f, repo, version, good)
}

// syncSources does one Sync of the Library by the rules, with the
// checked Secondaries, then gives each one the Library's .medialayer and
// its member.json.
func (c *Core) syncSources(ctx context.Context, f fs.Fs, repo *repoRecord, version int, targets []target) error {
	writeMember := func(t target, m memberRecord) error {
		if err := checkLease(ctx); err != nil {
			return err
		}
		b, _ := json.Marshal(m)
		if err := putBytes(ctx, t.dst, repoDir+"/member.json", b); err != nil {
			return fmt.Errorf("write member.json: %w", err)
		}
		return nil
	}
	// member.json says "copying" from before the first change until the
	// Sync ends, so a copy cut short is told from a finished one.
	before := map[string]memberRecord{}
	for i, t := range targets {
		before[t.s.ID] = t.member
		m := memberRecord{LibraryID: repo.LibraryID, Replica: t.s.ID, State: "copying", Generation: repo.Generation,
			Snapshot: t.member.Snapshot, Version: t.member.Version, VersionID: t.member.VersionID, SyncedAt: t.member.SyncedAt}
		if err := writeMember(t, m); err != nil {
			c.setMirror(t.s.ID, func(ms *mirrorState) { ms.state, ms.err = MirrorError, err.Error() })
			targets[i].dst = nil
			continue
		}
		targets[i].member = m
		if !t.s.Written {
			c.markWritten(t.s.ID)
		}
	}
	// From here on, stopping a source cuts the Sync short (SetStopped);
	// one stopped since its check is left out.
	c.setJob(func(j *jobStatus) { j.Phase, j.Step, j.Done, j.Total, j.Current = PhaseMirroring, "", 0, 0, "" })
	var live []target
	for _, t := range targets {
		if t.dst != nil && !c.stopped(t.s.ID) {
			live = append(live, t)
		}
	}
	wrote, err := c.engineSync(ctx, f, repo, live)
	c.mu.Lock()
	if wrote {
		c.primaryWrote = true // the index lists the Primary again
	}
	c.mu.Unlock()
	if errors.Is(err, errSyncStopped) {
		// Rule 1: nothing changed. Each member.json says what it said
		// before, and the Secondaries wait for the user (reportPlan).
		for _, t := range live {
			if before[t.s.ID].LibraryID == "" {
				continue // there was none: "copying" says a first copy was begun
			}
			if err := writeMember(t, before[t.s.ID]); errors.Is(err, errLeaseLost) {
				return err
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	snapName := snapshotName(version)
	for _, t := range live {
		c.mu.Lock()
		state := ""
		if m := c.mirrors[t.s.ID]; m != nil {
			state = m.state
		}
		c.mu.Unlock()
		if state == MirrorError {
			continue
		}
		if err := c.mirrorRepo(ctx, t.dst, repo, version, t.theirs); err != nil {
			if ctx.Err() != nil || errors.Is(err, errLeaseLost) {
				return err
			}
			c.setMirror(t.s.ID, func(m *mirrorState) { m.state, m.err = MirrorError, "copy .medialayer: "+err.Error() })
			continue
		}
		m := t.member
		switch state {
		case MirrorSynced:
			m.State, m.Snapshot, m.Version, m.VersionID, m.SyncedAt = "synced", snapName, version, t.versionID, time.Now().UTC()
			c.setMirror(t.s.ID, func(ms *mirrorState) { ms.version = version })
		case MirrorPaused:
			m.State = "paused"
		}
		if err := writeMember(t, m); err != nil {
			if ctx.Err() != nil || errors.Is(err, errLeaseLost) {
				return err
			}
			c.setMirror(t.s.ID, func(ms *mirrorState) { ms.state, ms.err = MirrorError, err.Error() })
		}
	}
	return nil
}

// markUnplugged shows a secondary that failed as offline if its disk is
// gone, unplugged after its check: plugging it in again then syncs it
// (the app's mount watch).
func (c *Core) markUnplugged(secs []source) {
	for _, s := range secs {
		if s.Remote == "" && diskOffline(s.Folder) {
			c.setMirror(s.ID, func(m *mirrorState) {
				if m.state == MirrorError {
					*m = mirrorState{state: MirrorOffline, err: errOffline.Error(), synced: m.synced, version: m.version}
				}
			})
		}
	}
}

// check opens a secondary and makes sure it is safe to write: empty or a
// copy of this library (or a first copy of it that was cut short), and
// not the primary, nor holding it. It then writes the secondary's probe
// file and, before the first copy, its member record.
func (c *Core) check(ctx context.Context, f fs.Fs, s source, repo *repoRecord, device, run string) (target, error) {
	t := target{s: s, probe: repoDir + "/probe/" + device + "-" + s.ID}
	if s.Remote == "" && diskOffline(s.Folder) {
		return t, errOffline
	}
	dst, err := c.openJobSource(ctx, s)
	if err != nil {
		return t, err
	}
	t.dst = dst
	// Written to before, and now gone: not filled again from scratch (a
	// folder deleted or moved by hand, a disk not mounted where it was).
	// One emptied by hand is filled again; one holding files but no
	// library is refused below, as any such folder is.
	if s.Written {
		if _, err := dst.List(ctx, ""); errors.Is(err, fs.ErrorDirNotFound) {
			return t, errors.New("this copy's folder is missing, so MediaLayer won't make it again and fill it from scratch. If you moved or deleted it on purpose, remove this source and add the folder again")
		}
	}
	have, err := listLibrary(ctx, dst, true)
	if err != nil {
		return t, fmt.Errorf("list %s: %w", s.Folder, err)
	}
	t.have = have
	if have.nested {
		return t, errors.New("this folder holds a MediaLayer library inside it, perhaps the primary; pick one outside it")
	}
	theirs, err := readRepo(ctx, dst)
	t.theirs = theirs
	if err != nil {
		return t, err
	}
	// member.json is written before the first copy, so a copy that was
	// cut short, with files but no repo.json yet, is still recognised.
	var mine memberRecord
	if b, err := readSmall(ctx, dst, repoDir+"/member.json"); err == nil {
		if err := json.Unmarshal(b, &mine); err != nil {
			return t, fmt.Errorf("member.json: %w", err)
		}
	} else if !absent(err) {
		return t, err
	}
	if !s.Written && (mine.LibraryID == repo.LibraryID || theirs != nil && theirs.LibraryID == repo.LibraryID) {
		c.markWritten(s.ID) // a copy from before this was recorded
	}
	switch {
	case theirs == nil && mine.LibraryID != "" && mine.LibraryID != repo.LibraryID:
		return t, errors.New("this folder holds part of a different MediaLayer library; pick an empty folder")
	case theirs == nil && mine.LibraryID == "" && len(have.files) > 0 && s.Adopt == "":
		return t, errors.New("this folder isn't empty and isn't a copy of this library; to bring its music in, remove this source and add the folder again")
	case theirs != nil && theirs.LibraryID != repo.LibraryID:
		return t, errors.New("this folder holds a different MediaLayer library; pick an empty folder or a copy of this library")
	case theirs != nil && theirs.Generation > repo.Generation && theirs.Primary.Replica == s.ID &&
		c.interruptedSwitch(theirs, repo.LibraryID, repo.Generation):
		c.mu.Lock()
		old := c.primaryID()
		c.mu.Unlock()
		return t, c.finishSwitch(ctx, f, theirs, old, repo)
	case theirs != nil && theirs.Generation > repo.Generation:
		return t, fmt.Errorf("this folder names a newer primary (generation %d, this device knows %d), so it was left alone",
			theirs.Generation, repo.Generation)
	case theirs != nil && theirs.Generation == repo.Generation && theirs.Primary.Replica != repo.Primary.Replica:
		return t, errors.New("this folder names a different primary under the same generation, so it was left alone")
	case s.ID == repo.Primary.Replica:
		return t, errors.New("this folder is the library's primary")
	}
	if err := checkLease(ctx); err != nil {
		return t, err
	}
	t.newProbe = !have.ownProbes[path.Base(t.probe)]
	at := time.Now()
	if s.sourceType() == smbType {
		at = probeTime
	}
	if err := putBytesAt(ctx, dst, t.probe, []byte(run), at); err != nil {
		return t, fmt.Errorf("write a probe file: %w", err)
	}
	if s.sourceType() == smbType {
		o, err := dst.NewObject(ctx, t.probe)
		if err != nil {
			return t, fmt.Errorf("read back the probe file: %w", err)
		}
		t.window = precisionSeen(probeTime, o.ModTime(ctx))
		switch t.window {
		case 0:
		case fs.ModTimeNotSupported:
			// Comparing by size alone would miss a retag that kept the
			// size, and there is no hash to compare instead.
			return t, errors.New("this server doesn't keep the modification times MediaLayer gives files, so it can't tell which files changed; it can't be a secondary")
		default:
			fs.Logf(dst, "the server keeps times to %v, so times are compared to that", t.window)
		}
	}
	b, err := readSmall(ctx, f, t.probe)
	if err != nil && !absent(err) {
		return t, err // can't tell whether it's the primary
	}
	if err == nil && string(b) == run {
		return t, errors.New("this folder is the primary itself")
	}
	if mine.LibraryID == repo.LibraryID {
		t.member = mine
	}
	return t, nil
}

// markWritten records that a secondary has been written to.
func (c *Core) markWritten(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.settings.Secondaries {
		if c.settings.Secondaries[i].ID == id && !c.settings.Secondaries[i].Written {
			c.settings.Secondaries[i].Written = true
			if err := c.saveSettings(); err != nil {
				fs.Errorf(nil, "save settings: %v", err)
			}
		}
	}
}

// isFull reports errors that mean the cloud or disk has no room left.
func isFull(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ENOSPC) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "storageQuotaExceeded") || (strings.Contains(msg, "quotaExceeded") && strings.Contains(msg, "storage"))
}

// absent reports errors that mean a file or folder isn't there.
func absent(err error) bool {
	return errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound)
}

// memberRecord is a secondary's .medialayer/member.json: which library
// it is a copy of, and whether the last sync to it finished. It says
// "copying" from before the first change of a sync until the sync ends,
// so a reader can tell a finished copy from one in progress or cut
// short; repo.json alone only says what it was last a copy of. A sync
// that pauses says "paused". One that fails before changing anything
// leaves the record as it was, so "synced" means it matched Snapshot at
// SyncedAt.
type memberRecord struct {
	LibraryID string `json:"library_id"`
	Replica   string `json:"replica"`
	State     string `json:"state"`              // "copying", "paused" or "synced"
	Snapshot  string `json:"snapshot,omitempty"` // the index snapshot it holds and matches
	Version   int    `json:"version,omitempty"`  // that snapshot's index version
	// VersionID is that version's id (the index's "version_id"), which
	// unlike the number names one index whichever device made it.
	VersionID string `json:"version_id,omitempty"`
	// Generation is the primary's generation it was synced under.
	Generation int64     `json:"generation,omitempty"`
	SyncedAt   time.Time `json:"synced_at,omitzero"`
	// Recent are the removals and replacements counted toward the day's
	// limit, one entry per sync, over the last 24 hours. Any device
	// syncing this folder reads and extends it.
	Recent []recentChange `json:"recent,omitempty"`
}

// recentChange is one sync's removals and replacements that counted
// toward the day's limit.
type recentChange struct {
	At      time.Time `json:"at"`
	Changes int       `json:"changes"`
}

// recentSince keeps the entries after since and returns them with their
// total.
func recentSince(rs []recentChange, since time.Time) ([]recentChange, int) {
	var out []recentChange
	n := 0
	for _, r := range rs {
		if r.At.After(since) && r.Changes > 0 {
			out = append(out, r)
			n += r.Changes
		}
	}
	return out, n
}

func readSmall(ctx context.Context, f fs.Fs, remote string) ([]byte, error) {
	o, err := f.NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(io.LimitReader(rc, 1<<16))
}

// updateMembers makes the primary's repo.json list exactly the primary and
// these secondaries, and returns it. (Each device lists its own
// secondaries for now; sharing them between devices comes later.)
func (c *Core) updateMembers(ctx context.Context, f fs.Fs, secs []source) (*repoRecord, error) {
	repo, err := readRepo(ctx, f)
	if err != nil {
		return nil, err
	}
	if repo == nil {
		return nil, errors.New("the primary has no repo.json yet")
	}
	healed := c.healPrimaryFolder(repo)
	want := []member{repo.Primary}
	for _, s := range secs {
		want = append(want, member{Replica: s.ID, Type: s.sourceType(), Remote: s.Remote, Folder: s.Folder})
	}
	same := len(want) == len(repo.Members)
	for i := 0; same && i < len(want); i++ {
		same = want[i] == repo.Members[i]
	}
	if same && !healed {
		return repo, nil
	}
	repo.Members = want
	if err := c.writeRepo(ctx, f, repo); err != nil {
		if !isFull(err) {
			return nil, err
		}
		// The secondaries still get the new list in their copy.
		fs.Errorf(f, "can't update members in the full primary's repo.json: %v", err)
	}
	return repo, nil
}

// healPrimaryFolder names this device's primary folder in repo after
// this device moved it (Move…), and reports a change. Only the device
// that moved it does: another may reach the same folder by another path.
func (c *Core) healPrimaryFolder(repo *repoRecord) bool {
	c.mu.Lock()
	id, folder, heal := c.primaryID(), c.settings.Folder, c.healPrimary
	c.healPrimary = false
	c.mu.Unlock()
	if !heal || repo.Primary.Replica != id || repo.Primary.Folder == folder {
		return false
	}
	repo.Primary.Folder = folder
	for i := range repo.Members {
		if repo.Members[i].Replica == id {
			repo.Members[i].Folder = folder
		}
	}
	return true
}

// writeRepo uploads repo.json to f.
func (c *Core) writeRepo(ctx context.Context, f fs.Fs, repo *repoRecord) error {
	if err := checkLease(ctx); err != nil {
		return err
	}
	b, err := json.MarshalIndent(repo, "", "  ")
	if err != nil {
		return err
	}
	// Put replaces an existing repo.json in place, on Drive too.
	return putBytes(ctx, f, repoDir+"/repo.json", b)
}

// mirrorRepo copies the library's own files to dst: the art packs the
// index refers to, the index's current version, and repo.json last, so a
// secondary with a repo.json can always open the library. They come from
// this device, not the primary, so a secondary has the newest index even
// when the primary couldn't take it. theirs is dst's repo.json before.
func (c *Core) mirrorRepo(ctx context.Context, dst fs.Fs, repo *repoRecord, version int, theirs *repoRecord) error {
	if err := c.uploadPacks(ctx, dst, c.currentDB()); err != nil {
		return err
	}
	name, local := snapshotName(version), c.localSnapshot(version)
	have, err := listRepoDir(ctx, dst, "snapshots")
	if err != nil {
		return err
	}
	if h, ok := have[name]; !ok || !sameFile(ctx, h, local) {
		if err := upload(ctx, dst, local, repoDir+"/snapshots/"+name); err != nil {
			return err
		}
	}
	for n, h := range have {
		if n != name {
			if err := checkLease(ctx); err != nil {
				return err
			}
			if err := h.Remove(ctx); err != nil {
				fs.Errorf(h, "remove old snapshot: %v", err)
			}
		}
	}
	if theirs != nil {
		a, _ := json.Marshal(theirs)
		b, _ := json.Marshal(repo)
		if bytes.Equal(a, b) {
			return nil // unchanged: don't add a revision on Drive
		}
	}
	return c.writeRepo(ctx, dst, repo)
}
