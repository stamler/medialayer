package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The log keeps entries newest first, skips a line cut short, and
// starts again past its size, keeping the last file.
func TestActivityLog(t *testing.T) {
	c := &Core{dataDir: t.TempDir()}
	c.logActivity(ActivityUser, "first")
	c.logActivity(ActivitySync, "second", "a detail")
	p := filepath.Join(c.dataDir, activityFile)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"at":"2026-12-17T10:00:00Z","kind":"sy`) // a quit mid-write
	_ = f.Close()
	c.logActivity(ActivityError, "third")
	got := c.Activity(0)
	var texts []string
	for _, e := range got {
		texts = append(texts, e.Text)
	}
	if strings.Join(texts, ",") != "third,second,first" {
		t.Fatalf("entries = %v", texts)
	}
	if len(got[1].Details) != 1 || got[1].Kind != ActivitySync {
		t.Errorf("second = %+v", got[1])
	}
	if got := c.Activity(2); len(got) != 2 {
		t.Errorf("limit 2 gave %d", len(got))
	}
	// Past its size the file starts again; the old one still reads.
	if err := os.WriteFile(p, append([]byte(`{"at":"2026-12-17T10:00:00Z","kind":"user","text":"old"}`+"\n"),
		make([]byte, activityMax)...), 0o600); err != nil {
		t.Fatal(err)
	}
	c.logActivity(ActivityUser, "new")
	texts = nil
	for _, e := range c.Activity(0) {
		texts = append(texts, e.Text)
	}
	if strings.Join(texts, ",") != "new,old" {
		t.Errorf("after rotation = %v", texts)
	}
}

// A sync logs what it did to files, one entry with each file.
func TestSyncLogsActivity(t *testing.T) {
	c, _, _ := newMirrorCore(t)
	for range 2 {
		if err := c.sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	var synced *ActivityEntry
	for _, e := range c.Activity(0) {
		if e.Kind == ActivitySync {
			synced = &e
			break
		}
	}
	if synced == nil || !strings.Contains(synced.Text, "copies made") || len(synced.Details) == 0 ||
		!strings.HasPrefix(synced.Details[0], "Copied ") {
		t.Fatalf("sync entry = %+v; all: %+v", synced, c.Activity(0))
	}
}
