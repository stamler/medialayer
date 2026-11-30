package core

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// Proton's "already exists" answer is debug logging only; other errors
// stay errors.
func TestQuietHandler(t *testing.T) {
	for _, tc := range []struct {
		level slog.Level
		want  string
	}{{slog.LevelWarn, ""}, {slog.LevelInfo, "level=INFO"}} {
		var b bytes.Buffer
		lv := new(slog.LevelVar)
		lv.Set(tc.level)
		l := slog.New(quietHandler{slog.NewTextHandler(&b, &slog.HandlerOptions{Level: lv})})
		l.Error("422 POST https://drive-api.proton.me/drive/shares/x/files: A file or folder with that name already exists (Code=2500, Status=422), Attempt 1")
		if got := b.String(); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("at %v: %q, want %q", tc.level, got, tc.want)
		}
		b.Reset()
		for _, m := range []string{
			"422 POST https://drive-api.proton.me/drive/shares/x/files: something else (Code=2001, Status=422), Attempt 1",
			"Failed to copy: a file with that name already exists (Code=2500, Status=422)",
			"a folder with that name already exists (Code=2500, Status=422)",
		} {
			b.Reset()
			l.Error(m)
			if !strings.Contains(b.String(), "level=ERROR") {
				t.Errorf("%q at %v: %q", m, tc.level, b.String())
			}
		}
	}
}
