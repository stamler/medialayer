package core

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
)

func TestNoPanic(t *testing.T) {
	var resp *http.Response
	b := captureLog(t)
	err := noPanic(context.Background(), "copy a.flac", func() error {
		_ = resp.StatusCode // as go-proton-api's CreateFile does with no answer
		return nil
	})
	if err == nil || !strings.Contains(b.String(), "recovered from a crash") {
		t.Fatalf("noPanic = %v after a panic, log %q", err, b.String())
	}
	if err := noPanic(context.Background(), "copy b.flac", func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	// A write cancelled on purpose still fails, but logs nothing.
	b.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := noPanic(ctx, "copy c.flac", func() error { _ = resp.StatusCode; return nil }); err == nil || b.Len() != 0 {
		t.Errorf("cancelled: %v, log %q", err, b.String())
	}
}

// captureLog sends the log to the buffer it returns until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	fs.SetLogger(slog.NewTextHandler(&b, nil))
	t.Cleanup(func() {
		if logging.handler == nil { // no Core yet: rclone's own default
			fs.SetLogger(slog.Default().Handler())
		} else {
			fs.SetLogger(logging.handler)
		}
	})
	return &b
}
