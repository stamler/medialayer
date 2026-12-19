package core

import (
	"context"
	"path"
	"strings"

	"github.com/rclone/rclone/fs"

	"github.com/stamler/medialayer/internal/media"
)

// InventoryEntry is one file as InventoryFile read it: its hashes and,
// for a track MediaLayer plays, its tags and format. The audio hash is
// made as the catalog's audio_sha256 is (index.AudioHashVersion), so the
// two can be matched.
type InventoryEntry struct {
	FileSHA256  []byte
	AudioSHA256 []byte      // nil for a file MediaLayer doesn't play
	Format      string      // "flac", "mp3", "m4a", "caf", "oga", or the extension of another file
	Codec       string      // "flac", "mp3", "alac", "aac", "vorbis", "opus"; "" if not known
	Info        *media.Info // tags and length; nil if not read
	Err         string      // what couldn't be read, if anything
}

// InventoryFile reads o in full, uncached and without a Core: the
// SHA-256 of the whole file, and for a track its tags and audio hash.
// A failure leaves what was read and says what failed in Err.
func InventoryFile(ctx context.Context, o fs.Object) InventoryEntry {
	var e InventoryEntry
	var errs []string
	e.Format = media.FormatOf(o.Remote())
	if e.Format == "" {
		e.Format = strings.ToLower(strings.TrimPrefix(path.Ext(o.Remote()), "."))
	} else {
		if info, err := readInfo(ctx, o); err != nil {
			errs = append(errs, "tags: "+err.Error())
		} else {
			info.Pictures = nil
			e.Info = info
		}
		audio, file, err := hashAudioSum(ctx, o, true)
		if err != nil {
			errs = append(errs, "audio hash: "+err.Error())
		}
		e.AudioSHA256, e.FileSHA256 = audio, file
		if e.Info != nil {
			e.Codec = libraryFormat(e.Info.Format, e.Info.BitDepth)
		}
	}
	if e.FileSHA256 == nil && ctx.Err() == nil {
		sum, err := hashFile(ctx, o)
		if err != nil {
			errs = append(errs, "file hash: "+err.Error())
		}
		e.FileSHA256 = sum
	}
	e.Err = strings.Join(errs, "; ")
	return e
}
