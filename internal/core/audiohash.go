package core

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"

	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/media"
)

// Audio hashes tell a tag edit from a change to the audio, and later
// the same track in two places. A file's audio_sha256 never covers its
// tags, so retagging a file leaves it as it was:
//
//   - Lossless files (FLAC) hash their decoded samples (see
//     media.HashFLACAudio), as the same audio can be encoded in several
//     ways.
//   - Lossy files (MP3) hash their audio bytes, the part left once the
//     tags at both ends are skipped (see media.AudioSpan): decoding them
//     again would not give back other audio.
//
// Indexing never reads audio. A background pass (hashpass.go) hashes
// every track of the primary after a sync, and sync hashes the two
// copies of a replaced file when it needs to (see mirror). Each file is
// read in full, once: the results are kept on this device in
// audio-hashes.json, by the file's MD5 where the cloud lists one (so a
// copy on another cloud, or the primary's file once it is on a
// secondary, is known too) and otherwise by folder, path, size and
// modification time. The primary's hash also goes into the index's
// audio_sha256, which reaches other devices with the next index version.

const (
	audioHashFile = "audio-hashes.json"
	// maxAudioHashes bounds audio-hashes.json, about 120 bytes an entry.
	maxAudioHashes = 50_000
)

// audioKey is the key a file's audio hash is kept under. It starts with
// index.AudioHashVersion, so hashes made another way are never reused.
func audioKey(ctx context.Context, f fs.Fs, o fs.Object) string {
	if !f.Features().SlowHash {
		if md5, _ := o.Hash(ctx, hash.MD5); md5 != "" {
			return fmt.Sprintf("v%s:md5:%s:%d", index.AudioHashVersion, md5, o.Size())
		}
	}
	return fmt.Sprintf("v%s:at:%s\x00%s:%d:%d", index.AudioHashVersion, fs.ConfigString(f), o.Remote(), o.Size(), o.ModTime(ctx).UnixNano())
}

// loadAudioHashes reads audio-hashes.json once. The caller holds c.mu.
func (c *Core) loadAudioHashes() {
	if c.audioHashes != nil {
		return
	}
	c.audioHashes = map[string]string{}
	b, err := os.ReadFile(filepath.Join(c.dataDir, audioHashFile))
	if err == nil {
		err = json.Unmarshal(b, &c.audioHashes)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fs.Errorf(nil, "%s: %v", audioHashFile, err)
		c.audioHashes = map[string]string{}
	}
}

// saveAudioHashes writes audio-hashes.json if it changed, dropping
// entries past the bound except those of this sync, keep.
func (c *Core) saveAudioHashes(keep map[string]bool) error {
	c.mu.Lock()
	if !c.audioHashesDirty {
		c.mu.Unlock()
		return nil
	}
	for k := range c.audioHashes {
		if len(c.audioHashes) <= maxAudioHashes {
			break
		}
		if !keep[k] {
			delete(c.audioHashes, k)
		}
	}
	b, err := json.Marshal(c.audioHashes)
	c.audioHashesDirty = false
	c.mu.Unlock()
	if err == nil {
		// A job's save and a stopping pass's can overlap.
		c.audioFileMu.Lock()
		err = writeFileAtomic(filepath.Join(c.dataDir, audioHashFile), b)
		c.audioFileMu.Unlock()
	}
	if err != nil {
		c.mu.Lock()
		c.audioHashesDirty = true
		c.mu.Unlock()
	}
	return err
}

// audioSHA returns the audio hash of o, a file in f, reading it in full
// unless the hash is known.
//
// With wantFile, it also returns the SHA-256 of the whole file when it
// read the file whole to hash its audio (FLAC, native or in Ogg), and nil
// otherwise.
func (c *Core) audioSHA(ctx context.Context, f fs.Fs, o fs.Object, wantFile bool) (audio, file []byte, err error) {
	key := audioKey(ctx, f, o)
	c.mu.Lock()
	c.loadAudioHashes()
	known := c.audioHashes[key]
	c.mu.Unlock()
	// The index's audio_sha256 is never read back here: a file rewritten
	// with its size and time kept would still match its row.
	sha, err := hex.DecodeString(known)
	if known == "" || err != nil || len(sha) != sha256.Size {
		if sha, file, err = hashAudioSum(ctx, o, wantFile); err != nil {
			return nil, nil, err
		}
		c.rememberAudioSHA(key, sha)
	}
	return sha, file, nil
}

// storeAudioSHA records the primary file o's hash in db, reporting
// whether a row took it.
func storeAudioSHA(ctx context.Context, db *index.DB, o fs.Object, sha []byte) (bool, error) {
	return db.SetAudioSHA(o.Remote(), o.Size(), o.ModTime(ctx).UnixMilli(), sha)
}

func (c *Core) rememberAudioSHA(key string, sha []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.audioHashes[key] = hex.EncodeToString(sha)
	c.audioHashesDirty = true
}

// audioDamage is a failure to hash a file that lies in the file itself:
// it was read without a read error, and its audio doesn't decode (or
// doesn't match its own checksums or sample count).
type audioDamage struct{ err error }

func (d *audioDamage) Error() string { return d.err.Error() }
func (d *audioDamage) Unwrap() error { return d.err }

// readWatch notes whether any read of the file being hashed failed, so
// a decoder's error that follows a lost connection isn't taken for
// damage. hashAudio puts one in the context it reads with.
type readWatch struct {
	mu     sync.Mutex
	failed bool
}

type readWatchKey struct{}

// noteRead records err, a read's or an open's, in ctx's readWatch, if it
// has one and err is an error rather than the end of the file.
func noteRead(ctx context.Context, err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	if w, ok := ctx.Value(readWatchKey{}).(*readWatch); ok {
		w.mu.Lock()
		w.failed = true
		w.mu.Unlock()
	}
}

// hashAudio reads o in full and returns its audio hash. An error that is
// the file's own, not a read's, is an *audioDamage.
func hashAudio(ctx context.Context, o fs.Object) ([]byte, error) {
	sha, _, err := hashAudioSum(ctx, o, false)
	return sha, err
}

// hashAudioSum is hashAudio that, with wantFile, also returns the
// SHA-256 of the whole file where it reads the whole file anyway (FLAC,
// native or in Ogg; the rest after the audio is read too), and nil
// otherwise or if that rest couldn't be read.
func hashAudioSum(ctx context.Context, o fs.Object, wantFile bool) (audio, file []byte, err error) {
	format := mediaFormat(o.Remote())
	switch format {
	case "flac", "mp3", "m4a", "caf", "oga":
	default:
		return nil, nil, fmt.Errorf("%s is not an audio file MediaLayer reads", path.Base(o.Remote()))
	}
	w := &readWatch{}
	sha, file, err := hashAudioFormat(context.WithValue(ctx, readWatchKey{}, w), o, format, wantFile)
	if err != nil && ctx.Err() == nil {
		w.mu.Lock()
		failed := w.failed
		w.mu.Unlock()
		if !failed {
			err = &audioDamage{err}
		}
	}
	if err != nil {
		file = nil
	}
	return sha, file, err
}

func hashAudioFormat(ctx context.Context, o fs.Object, format string, wantFile bool) (audio, file []byte, err error) {
	switch format {
	case "flac", "oga":
		rc, err := o.Open(ctx)
		if err != nil {
			noteRead(ctx, err)
			return nil, nil, err
		}
		defer func() { _ = rc.Close() }()
		var src io.Reader = rc
		sum := sha256.New()
		if wantFile {
			src = io.TeeReader(rc, sum)
		}
		sized := &sizedReader{ctx: ctx, r: src, want: o.Size()}
		r := bufio.NewReaderSize(ctxReader{ctx, sized}, 1<<20)
		if format == "oga" {
			audio, err = media.HashOggFLAC(r)
		} else {
			audio, err = media.HashFLACAudio(r)
		}
		if err != nil || !wantFile {
			return audio, nil, err
		}
		// What the decoder left (an ID3v1 tag, say), so the sum covers
		// the whole file. The tee sits below the buffer, so bytes buffered
		// but not decoded are summed already.
		if _, err := io.Copy(io.Discard, ctxReader{ctx, sized}); err != nil || sized.got != o.Size() {
			return audio, nil, nil
		}
		return audio, sum.Sum(nil), nil
	case "mp3":
		audio, err = hashAudioBytes(ctx, o, "mp3")
	case "m4a":
		audio, err = media.HashMP4Audio(objectFetch(ctx, o), objectOpen(ctx, o), o.Size())
	default: // caf
		audio, err = media.HashCAFAudio(objectFetch(ctx, o), objectOpen(ctx, o), o.Size())
	}
	return audio, nil, err
}

// hashFile returns the SHA-256 of the whole of o, reading it in full.
func hashFile(ctx context.Context, o fs.Object) ([]byte, error) {
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	sum := sha256.New()
	// In 1 MB reads: on SMB each read is a round trip.
	n, err := io.CopyBuffer(sum, ctxReader{ctx, rc}, make([]byte, 1<<20))
	if err != nil {
		return nil, err
	}
	if n != o.Size() {
		return nil, fmt.Errorf("read %d of %d bytes: %w", n, o.Size(), io.ErrUnexpectedEOF)
	}
	return sum.Sum(nil), nil
}

// ctxReader stops reading once ctx is done, as some backends' reads
// (a local disk's) don't watch it. A read that fails is noted in ctx's
// readWatch, if it has one.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		noteRead(r.ctx, err)
		return 0, err
	}
	n, err := r.r.Read(p)
	noteRead(r.ctx, err)
	return n, err
}

// sizedReader notes a body that ends (io.EOF) before want bytes, the
// length the cloud lists, in ctx's readWatch: the object is shorter than
// listed, or the connection ended without an error, which is not the
// file's fault. want < 0 means unknown.
type sizedReader struct {
	ctx       context.Context
	r         io.Reader
	want, got int64
}

func (s *sizedReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.got += int64(n)
	if errors.Is(err, io.EOF) && s.want >= 0 && s.got < s.want {
		noteRead(s.ctx, io.ErrUnexpectedEOF)
	}
	return n, err
}

// objectFetch reads small pieces of o with range requests.
func objectFetch(ctx context.Context, o fs.Object) media.FetchFunc {
	return func(offset, length int64) ([]byte, error) {
		if length <= 0 {
			return nil, nil
		}
		rc, err := o.Open(ctx, &fs.RangeOption{Start: offset, End: offset + length - 1})
		if err != nil {
			noteRead(ctx, err)
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		want := spanLen(o, offset, length)
		b, err := readSpan(io.LimitReader(ctxReader{ctx, rc}, length), want)
		if err == nil && want >= 0 && int64(len(b)) < want {
			// The body ended early: the object is shorter than listed, or
			// the connection ended without an error. Not the file's fault.
			noteRead(ctx, io.ErrUnexpectedEOF)
		}
		return b, err
	}
}

// objectOpen opens a stretch of o for a long read.
func objectOpen(ctx context.Context, o fs.Object) media.OpenFunc {
	return func(offset, length int64) (io.ReadCloser, error) {
		rc, err := o.Open(ctx, &fs.RangeOption{Start: offset, End: offset + length - 1})
		if err != nil {
			noteRead(ctx, err)
			return nil, err
		}
		return struct {
			io.Reader
			io.Closer
		}{bufio.NewReaderSize(ctxReader{ctx, &sizedReader{ctx: ctx, r: io.LimitReader(rc, length),
			want: spanLen(o, offset, length)}}, 1<<20), rc}, nil
	}
}

// hashAudioBytes returns the SHA-256 of o's audio bytes, for a lossy
// format.
func hashAudioBytes(ctx context.Context, o fs.Object, format string) ([]byte, error) {
	fetch := objectFetch(ctx, o)
	span, err := media.AudioSpan(fetch, o.Size(), format)
	if err != nil {
		return nil, err
	}
	start, end := span.Start, span.End
	rc, err := o.Open(ctx, &fs.RangeOption{Start: start, End: end - 1})
	if err != nil {
		noteRead(ctx, err)
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	// In 1 MB reads: on SMB each read is a round trip.
	n, err := io.CopyBuffer(h, io.LimitReader(ctxReader{ctx, rc}, end-start), make([]byte, 1<<20))
	if err != nil {
		return nil, err
	}
	if n != end-start {
		noteRead(ctx, io.ErrUnexpectedEOF) // shorter than listed: not damage
		return nil, fmt.Errorf("read %d of %d audio bytes: %w", n, end-start, io.ErrUnexpectedEOF)
	}
	return h.Sum(nil), nil
}
