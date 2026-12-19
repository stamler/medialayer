package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A Sync that fails before it imports anything (Proton's server
// answered 502 while it published, say) is tried again by itself, and
// the retry goes on once the cause is gone.
func TestSyncRetriesAFailureBeforeImporting(t *testing.T) {
	quietLease(t)
	old := syncRetryWait
	syncRetryWait = 100 * time.Millisecond
	t.Cleanup(func() { syncRetryWait = old })
	c, lib, _ := newMirrorCore(t)
	t.Cleanup(func() { _ = c.Close() })
	if err := os.Chmod(lib, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lib, 0o755) })
	if st := runSync(t, c); st.Job.Phase != PhaseError {
		t.Fatalf("job with an unreadable primary = %+v", st.Job)
	}
	c.mu.Lock()
	retry := c.retry != nil
	c.mu.Unlock()
	if !retry {
		t.Fatal("the failed sync is not tried again")
	}
	if err := os.Chmod(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		c.mu.Lock()
		phase, running, fails := c.job.Phase, c.jobDone != nil, c.syncFails
		c.mu.Unlock()
		if !running && phase == PhaseDone && fails == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no retry went on: phase %s, running %v, fails %d", phase, running, fails)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A job that isn't a Sync and imports nothing is not tried again.
func TestNoRetryForOtherJobs(t *testing.T) {
	quietLease(t)
	c, _, _ := newMirrorCore(t)
	t.Cleanup(func() { _ = c.Close() })
	c.mu.Lock()
	err := c.startJobLocked(func(context.Context) error { return errors.New("test") })
	done := c.jobDone
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	c.mu.Lock()
	retry := c.retry
	c.mu.Unlock()
	if retry != nil {
		t.Error("tried again")
	}
}

// A failed job starts the hash pass, which fills the start cache, while
// the app waits to sync again; a half-made index keeps the cache's
// entries.
func TestFailedJobStartsTheHashPass(t *testing.T) {
	quietLease(t)
	for _, jobErr := range []error{errors.New("test"), errLeaseLost, &leaseBusyError{name: "other"}} {
		t.Run(jobErr.Error(), func(t *testing.T) {
			c, _, _ := newMirrorCore(t)
			t.Cleanup(func() { _ = c.Close() })
			if err := c.index(context.Background(), c.fsys); err != nil {
				t.Fatal(err)
			}
			if h := c.Status().AudioHashes; h != nil && h.Total != 0 {
				t.Fatalf("a pass ran before the job: %+v", h)
			}
			stray := filepath.Join(c.startDir(), "ab", "ab01")
			write(t, stray, []byte("x"))
			c.mu.Lock()
			err := c.startJobLocked(func(context.Context) error { return jobErr })
			done := c.jobDone
			c.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			<-done
			c.waitHashPass()
			if h := c.Status().AudioHashes; h == nil || h.Total != 3 {
				t.Fatalf("audio hashes after a failed job = %+v, want a pass over 3 tracks", h)
			}
			if _, err := os.Stat(stray); err != nil {
				t.Fatalf("an index never published pruned the start cache: %v", err)
			}
		})
	}
}
