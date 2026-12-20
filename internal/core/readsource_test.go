package core

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs"
)

func TestStreamReadsFromFasterSecondary(t *testing.T) {
	ctx := context.Background()
	c, lib, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if st := mirrorOf(t, c, "sec1"); st.State != MirrorSynced {
		t.Fatalf("secondary %+v, want synced", st)
	}
	idOf := func(p string) string {
		var id string
		if err := c.currentDB().SQL().QueryRow(`SELECT id FROM file WHERE path = ?`, p).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	get := func(id string) []byte {
		t.Helper()
		resp, err := http.Get(c.Status().StreamBase + id + ".flac")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, b)
		}
		return b
	}
	// The secondary's copy is marked, keeping its size, to tell which
	// source a stream read.
	mark := func(rel string) (primary, marked []byte) {
		t.Helper()
		primary, _ = os.ReadFile(filepath.Join(lib, rel))
		marked = bytes.Repeat([]byte{'s'}, len(primary))
		write(t, filepath.Join(sec, rel), marked)
		return primary, marked
	}
	one, two := "audio/music/A/Album/01.flac", "audio/music/A/Album/02.flac"
	p1, s1 := mark(one)
	p2, _ := mark(two)
	id1, id2 := idOf(one), idOf(two)

	// A local primary is as fast as a local secondary: it is read.
	if b := get(id1); !bytes.Equal(b, p1) {
		t.Errorf("local primary: read %d bytes not from the primary", len(b))
	}
	// A cloud primary: the local secondary is read instead.
	c.mu.Lock()
	c.settings.PrimaryRemote = "gdrive"
	c.mu.Unlock()
	c.stream.forgetAll()
	if b := get(id1); !bytes.Equal(b, s1) {
		t.Errorf("cloud primary: read %d bytes not from the secondary", len(b))
	}
	// The status says where the track streams from, for the app's icon.
	if p := mirrorOf(t, c, "sec1").Playing; len(p) != 1 || p[0] != id1 {
		t.Errorf("secondary playing = %v, want [%s]", p, id1)
	}
	// A copy of another size than the index's is passed over.
	write(t, filepath.Join(sec, two), p2[:len(p2)-1])
	if b := get(id2); !bytes.Equal(b, p2) {
		t.Errorf("short copy: read %d bytes not from the primary", len(b))
	}
	// Once file rows change, the secondary isn't current until it syncs.
	db := c.currentDB()
	if err := db.SetMeta("files_dirty", "1"); err != nil {
		t.Fatal(err)
	}
	if b := get(id1); !bytes.Equal(b, p1) {
		t.Errorf("index changed: read %d bytes not from the primary", len(b))
	}
	if err := db.SetMeta("files_dirty", "0"); err != nil {
		t.Fatal(err)
	}
	if b := get(id1); !bytes.Equal(b, s1) {
		t.Errorf("index as synced: read %d bytes not from the secondary", len(b))
	}
	// The disk goes away with the secondary's object cached: the open
	// fails, and the same request reads the primary.
	member, err := os.ReadFile(filepath.Join(sec, ".medialayer/member.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(sec); err != nil {
		t.Fatal(err)
	}
	if b := get(id1); !bytes.Equal(b, p1) {
		t.Errorf("secondary gone: read %d bytes not from the primary", len(b))
	}
	if st := c.Status().Sources; len(st[0].Playing) != 2 || st[0].Playing[1] != id1 || len(st[1].Playing) != 0 {
		t.Errorf("after the fallback: primary playing %v, secondary %v", st[0].Playing, st[1].Playing)
	}
	// After a relaunch (no sync yet on this one) the last sync is
	// trusted, but not once a sync on this launch failed.
	write(t, filepath.Join(sec, one), s1)
	write(t, filepath.Join(sec, ".medialayer/member.json"), member)
	c.stream.forgetAll()
	c.stream.mu.Lock()
	clear(c.stream.down)
	c.stream.mu.Unlock()
	c.mu.Lock()
	delete(c.mirrors, "sec1")
	c.mu.Unlock()
	if b := get(id1); !bytes.Equal(b, p1) {
		t.Errorf("relaunched, member.json not read yet: read %d bytes not from the primary", len(b))
	}
	c.seedMirrors(ctx) // as a sync's start does
	if st := mirrorOf(t, c, "sec1"); st.State != MirrorSynced || st.Version == 0 {
		t.Errorf("seeded status %+v, want synced at the index's version", st)
	}
	if b := get(id1); !bytes.Equal(b, s1) {
		t.Errorf("relaunched: read %d bytes not from the secondary", len(b))
	}
	c.setMirror("sec1", func(m *mirrorState) { m.state = MirrorError })
	if b := get(id1); !bytes.Equal(b, p1) {
		t.Errorf("sync failed: read %d bytes not from the primary", len(b))
	}
	// After a relaunch, a secondary whose member.json names another
	// version is never read.
	c.setMirror("sec1", func(m *mirrorState) { m.state = MirrorSynced })
	c.mu.Lock()
	delete(c.mirrors, "sec1")
	c.mu.Unlock()
	c.stream.forgetAll()
	write(t, filepath.Join(sec, ".medialayer/member.json"), bytes.Replace(member, []byte(`"version_id":"`), []byte(`"version_id":"x`), 1))
	c.seedMirrors(ctx)
	if b := get(id1); !bytes.Equal(b, p1) {
		t.Errorf("member.json at another version: read %d bytes not from the primary", len(b))
	}
}

// A secondary that was synced is read while the next Sync runs, also
// when that Sync makes a new version for hashes alone, but not once the
// Sync changes it, nor when its last Sync failed or left it behind.
func TestStreamReadsSecondaryDuringSync(t *testing.T) {
	ctx := context.Background()
	c, _, sec := newMirrorCore(t)
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	reads := func() bool { // as with a cloud primary
		c.mu.Lock()
		was := c.settings.PrimaryRemote
		c.settings.PrimaryRemote = "gdrive"
		c.mu.Unlock()
		n := len(c.readSources())
		c.mu.Lock()
		c.settings.PrimaryRemote = was
		c.mu.Unlock()
		return n == 1
	}
	// check runs a Sync, and checks the secondary as the Sync has read, or
	// copied, the file at rel.
	check := func(what, rel string, want bool) {
		t.Helper()
		seen := false
		c.onRead = func(p string) {
			if p != rel {
				return
			}
			seen = true
			if st := mirrorOf(t, c, "sec1").State; st != MirrorSyncing || reads() != want {
				t.Errorf("%s: state %q, read %v; want syncing, %v", what, st, !want, want)
			}
		}
		defer func() { c.onRead = nil }()
		if err := c.sync(ctx); err != nil {
			t.Fatal(err)
		}
		if !seen {
			t.Fatalf("%s: the Sync never got to %s", what, rel)
		}
	}
	// add puts a file on the secondary that the next Sync reads.
	add := func(name string) string {
		rel := "audio/music/Extras/" + name
		write(t, filepath.Join(sec, rel), []byte(name))
		return rel
	}
	check("a Sync", add("new1.txt"), true)
	c.setMirror("sec1", func(m *mirrorState) { m.state = MirrorSyncing })
	if reads() {
		t.Error("read though its last Sync left it behind")
	}
	c.setMirror("sec1", func(m *mirrorState) { m.state = MirrorSynced })
	if err := c.currentDB().SetMeta("dirty", "1"); err != nil {
		t.Fatal(err)
	}
	check("a new version for hashes", add("new2.txt"), true)

	gone := "audio/music/Extras/07.txt"
	if err := os.Remove(filepath.Join(sec, gone)); err != nil {
		t.Fatal(err)
	}
	changing, read := false, false
	src := source{ID: "sec1", Folder: sec}
	f, err := c.openJobSource(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	c.jobFs = map[string]fs.Fs{fsKey(src): newObjectFs{f, func(p string) {
		if p == gone {
			changing, read = true, read || reads()
		}
	}}}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	c.jobFs = nil
	if !changing || read {
		t.Errorf("as the Sync changes it: seen %v, read %v; want seen and not read", changing, read)
	}

	c.setMirror("sec1", func(m *mirrorState) { m.state = MirrorError })
	check("after a failed Sync", add("new3.txt"), false)
}

// newObjectFs tells hook of each file looked up by its path.
type newObjectFs struct {
	fs.Fs
	hook func(p string)
}

func (f newObjectFs) NewObject(ctx context.Context, p string) (fs.Object, error) {
	f.hook(p)
	return f.Fs.NewObject(ctx, p)
}

func TestReadRank(t *testing.T) {
	if readRank(source{}) != 0 || readRank(source{Remote: localPrimary}) != 0 || readRank(source{Remote: "gdrive"}) != 2 {
		t.Error("wrong ranks")
	}
}
