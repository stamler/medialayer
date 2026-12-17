package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// What the user asked for a later Sync survives a quit before it.
func TestRequestsSurviveAQuit(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c.mu.Lock()
	c.pendingOp = &pendingOp{kind: "restore", trash: []trashKey{{"F1", at}}}
	c.approvedPause = "pause-key"
	c.movesYes, c.movesNo = map[string]bool{"y": true}, map[string]bool{"n": true}
	c.keepRequestsLocked()
	c.mu.Unlock()
	_ = c.Close() // the app quits without a Sync

	c2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c2.Close() })
	c2.mu.Lock()
	op, pause, yes, no := c2.pendingOp, c2.approvedPause, c2.movesYes["y"], c2.movesNo["n"]
	c2.mu.Unlock()
	if op == nil || op.kind != "restore" || len(op.trash) != 1 || op.trash[0] != (trashKey{"F1", at}) {
		t.Errorf("op = %+v", op)
	}
	if pause != "pause-key" || !yes || !no {
		t.Errorf("pause %q, moves yes %v no %v", pause, yes, no)
	}

	// A Sync takes them: they stay kept while it runs (a quit during it
	// does them again), and go when it is over.
	c2.mu.Lock()
	c2.opInFlight, c2.pendingOp = c2.pendingOp, nil
	c2.pauseInFlight, c2.approvedPause = c2.approvedPause, ""
	c2.keepRequestsLocked()
	c2.mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, requestsFile)); err != nil {
		t.Fatalf("requests not kept during the Sync: %v", err)
	}
	c2.mu.Lock()
	c2.opInFlight, c2.pauseInFlight = nil, ""
	c2.movesKeptLocked(c2.answeredLocked())
	c2.keepRequestsLocked()
	c2.mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, requestsFile)); !os.IsNotExist(err) {
		t.Errorf("requests kept after the Sync: %v", err)
	}
}
