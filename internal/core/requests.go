package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
)

// What the user asked for that a later Sync does is kept in
// requests.json in the data folder as well as in memory, so that a quit
// before that Sync forgets none of it: a Trash view action (Delete from
// Library, Restore, Empty Trash, Split into Tracks), the yes to a paused
// Sync, and the answers about moved files. Each is kept until the Sync
// that does it is over; a quit during that Sync leaves it there, and the
// next one does it again.

const requestsFile = "requests.json"

// savedRequests is requests.json.
type savedRequests struct {
	Op            *savedOp `json:"op,omitempty"`
	ApprovedPause string   `json:"approved_pause,omitempty"`
	MovesYes      []string `json:"moves_yes,omitempty"`
	MovesNo       []string `json:"moves_no,omitempty"`
}

// savedOp is a pendingOp as kept.
type savedOp struct {
	Kind  string          `json:"kind"`
	IDs   []string        `json:"ids,omitempty"`
	Trash []savedTrashKey `json:"trash,omitempty"`
}

type savedTrashKey struct {
	FileID    string    `json:"file_id"`
	DeletedAt time.Time `json:"deleted_at"`
}

func (op *pendingOp) saved() *savedOp {
	if op == nil {
		return nil
	}
	s := &savedOp{Kind: op.kind, IDs: op.ids}
	for _, k := range op.trash {
		s.Trash = append(s.Trash, savedTrashKey{k.fileID, k.deletedAt})
	}
	return s
}

func (s *savedOp) op() *pendingOp {
	if s == nil {
		return nil
	}
	op := &pendingOp{kind: s.Kind, ids: s.IDs}
	for _, k := range s.Trash {
		op.trash = append(op.trash, trashKey{k.FileID, k.DeletedAt})
	}
	return op
}

// loadRequestsLocked takes up what requests.json kept from the last
// session. The caller holds c.mu, or is Open.
func (c *Core) loadRequestsLocked() {
	b, err := os.ReadFile(filepath.Join(c.dataDir, requestsFile))
	if err != nil {
		return
	}
	var r savedRequests
	if err := json.Unmarshal(b, &r); err != nil {
		fs.Errorf(nil, "%s: %v", requestsFile, err)
		return
	}
	c.pendingOp = r.Op.op()
	c.approvedPause = r.ApprovedPause
	if len(r.MovesYes)+len(r.MovesNo) > 0 {
		c.movesYes, c.movesNo = map[string]bool{}, map[string]bool{}
		for _, id := range r.MovesYes {
			c.movesYes[id] = true
		}
		for _, id := range r.MovesNo {
			c.movesNo[id] = true
		}
	}
	c.requestsKept = r
	var what []string
	if r.Op != nil {
		what = append(what, "what you asked in the Trash")
	}
	if r.ApprovedPause != "" {
		what = append(what, "your approval of a source's changes")
	}
	if len(r.MovesYes)+len(r.MovesNo) > 0 {
		what = append(what, "your answer about moved files")
	}
	if len(what) > 0 {
		c.logActivity(ActivityRecover, "Picked up "+strings.Join(what, ", ")+" from before MediaLayer quit; the next sync does it")
	}
}

// keepRequestsLocked writes what is asked now: the Trash view action
// waiting or being done, the yes to a pause, and the moves answered
// since the last Sync that ended well. The caller holds c.mu.
func (c *Core) keepRequestsLocked() {
	r := savedRequests{Op: c.pendingOp.saved(), ApprovedPause: c.approvedPause}
	if r.Op == nil {
		r.Op = c.opInFlight.saved()
	}
	if r.ApprovedPause == "" {
		r.ApprovedPause = c.pauseInFlight
	}
	for id := range c.movesYes {
		if !c.movesKept[id] {
			r.MovesYes = append(r.MovesYes, id)
		}
	}
	for id := range c.movesNo {
		if !c.movesKept[id] {
			r.MovesNo = append(r.MovesNo, id)
		}
	}
	slices.Sort(r.MovesYes)
	slices.Sort(r.MovesNo)
	if r.Op == nil && r.ApprovedPause == "" && len(r.MovesYes)+len(r.MovesNo) == 0 {
		if c.requestsKept.Op != nil || c.requestsKept.ApprovedPause != "" ||
			len(c.requestsKept.MovesYes)+len(c.requestsKept.MovesNo) > 0 {
			if err := os.Remove(filepath.Join(c.dataDir, requestsFile)); err != nil && !os.IsNotExist(err) {
				fs.Errorf(nil, "%s: %v", requestsFile, err)
				return
			}
		}
		c.requestsKept = r
		return
	}
	b, err := json.Marshal(r)
	if err != nil {
		fs.Errorf(nil, "%s: %v", requestsFile, err)
		return
	}
	if err := writeFileAtomic(filepath.Join(c.dataDir, requestsFile), b); err != nil {
		fs.Errorf(nil, "%s: %v", requestsFile, err)
		return
	}
	c.requestsKept = r
}

// answeredLocked are the ids of the moves answered so far, which a Sync
// starting now uses. The caller holds c.mu.
func (c *Core) answeredLocked() []string {
	var ids []string
	for id := range c.movesYes {
		ids = append(ids, id)
	}
	for id := range c.movesNo {
		ids = append(ids, id)
	}
	return ids
}

// movesKeptLocked marks these answers as done: a Sync that used them
// ended well, and kept the facts they gave, so requests.json need not
// keep them. Answers given since stay kept. The caller holds c.mu and
// writes requests.json.
func (c *Core) movesKeptLocked(ids []string) {
	if c.movesKept == nil {
		c.movesKept = map[string]bool{}
	}
	for _, id := range ids {
		c.movesKept[id] = true
	}
}
