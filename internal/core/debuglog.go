package core

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	rtdebug "runtime/debug"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
)

// The log goes to stderr and to a file, as an app opened from Finder has
// no stderr anyone reads. Debug logging, on until turned off in the
// Library menu, adds rclone's info lines and MediaLayer's own timings and
// security key steps (never a PIN). Throttling is logged either way.
var logging struct {
	once    sync.Once
	level   slog.LevelVar
	path    string
	handler slog.Handler // installed here, so a test that swaps rclone's logger can restore it
}

// maxLogSize is how big the log grows before it starts again, keeping
// the last one as MediaLayer.log.1.
const maxLogSize = 10 << 20

func logPath(dataDir string) string {
	// Tests keep to their own folder, out of the app's log.
	if home, err := os.UserHomeDir(); err == nil && runtime.GOOS == "darwin" && !testing.Testing() {
		return filepath.Join(home, "Library", "Logs", "MediaLayer.log")
	}
	return filepath.Join(dataDir, "MediaLayer.log")
}

// setupLogging opens the log file once and sets the level.
func setupLogging(dataDir string, debug bool) {
	logging.once.Do(func() {
		var w io.Writer = os.Stderr
		p := logPath(dataDir)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
			if st, err := os.Stat(p); err == nil && st.Size() > maxLogSize {
				_ = os.Rename(p, p+".1")
			}
			if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				w, logging.path = io.MultiWriter(os.Stderr, f), p
				// A crash's Go stack goes to stderr only, which nobody
				// keeps for an app opened from Finder; keep it here too.
				if !testing.Testing() {
					_ = rtdebug.SetCrashOutput(f, rtdebug.CrashOptions{})
					rtdebug.SetTraceback("all")
				}
			}
		}
		logging.handler = quietHandler{slog.NewTextHandler(w, &slog.HandlerOptions{Level: &logging.level, ReplaceAttr: levelName})}
		fs.SetLogger(logging.handler)
	})
	level := fs.LogLevelNotice
	if debug {
		level = fs.LogLevelInfo
	}
	fs.GetConfig(context.Background()).LogLevel = level
	logging.level.Set(fs.LogLevelToSlog(level))
}

// SetDebug turns debug logging on or off and remembers it.
func (c *Core) SetDebug(on bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.settings.DebugOff
	c.settings.DebugOff = !on
	if err := c.saveSettings(); err != nil {
		c.settings.DebugOff = was
		return err
	}
	setupLogging(c.dataDir, on)
	fs.Logf(nil, "debug logging %s", map[bool]string{true: "on", false: "off"}[on])
	return nil
}

// defaultTransfers is how many files a sync copies or imports at once,
// unless the user picked another number; maxTransfers is the most.
const (
	defaultTransfers = 3
	maxTransfers     = 8
)

// importBatch is the most files one sync imports; a sync that leaves
// more goes on with the next batch at once, so a long import is saved,
// and shows in the library, as it goes.
var importBatch = 500 // a var for the tests

// A Sync that fails (Proton's server answered 502, say) is tried again
// syncRetryWait later, up to syncRetries times in a row.
const syncRetries = 5

var syncRetryWait = 2 * time.Minute // a var for the tests

func (c *Core) transfersLocked() int {
	if n := c.settings.Transfers; n > 0 {
		return min(n, maxTransfers)
	}
	return defaultTransfers
}

// SetTransfers sets how many files a sync copies or imports at once,
// from the next sync on: 1 to maxTransfers.
func (c *Core) SetTransfers(n int) error {
	if n < 1 || n > maxTransfers {
		return fmt.Errorf("files at once must be 1 to %d", maxTransfers)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.settings.Transfers
	c.settings.Transfers = n
	if err := c.saveSettings(); err != nil {
		c.settings.Transfers = was
		return err
	}
	return nil
}

// quietHandler logs Proton Drive's "already exists" answer as info, for
// debug logging only. rclone's Proton backend writes each file by first
// asking to create it, and on a file that exists that answer comes before
// it adds a new version. Its HTTP client logs every failed request twice,
// once per attempt ("..., Attempt 1") and once when it gives up (the same
// text alone), so each rewrite of a file, such as the sync lock renewed
// every two minutes, logged an error.
type quietHandler struct{ slog.Handler }

// protonExists is how the HTTP client logs that answer to its request, and
// only that: a folder that exists (posted to /folders, not /files) and
// any error the backend returns with the same code (worded otherwise, as
// a copy that failed) stay errors.
var protonExists = regexp.MustCompile(`^422 POST \S+/files: A file or folder with that name already exists \(Code=2500, Status=422\)(, Attempt \d+)?$`)

func (h quietHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level > slog.LevelInfo && protonExists.MatchString(r.Message) {
		r.Level = slog.LevelInfo
		if !h.Handler.Enabled(ctx, r.Level) {
			return nil
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h quietHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return quietHandler{h.Handler.WithAttrs(as)}
}

func (h quietHandler) WithGroup(name string) slog.Handler {
	return quietHandler{h.Handler.WithGroup(name)}
}

// levelName names rclone's levels as rclone does (NOTICE, not INFO+2).
func levelName(groups []string, a slog.Attr) slog.Attr {
	if a.Key == slog.LevelKey && len(groups) == 0 {
		if l, ok := a.Value.Any().(slog.Level); ok {
			switch {
			case l >= fs.SlogLevelCritical:
				a.Value = slog.StringValue("CRITICAL")
			case l == fs.SlogLevelNotice:
				a.Value = slog.StringValue("NOTICE")
			}
		}
	}
	return a
}
