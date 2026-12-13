// mlinventory lists every file of a folder on this computer with its
// hashes, format and tags, reading only: it writes nothing to the
// folder. Each file is read in full for the SHA-256 of the whole file
// and, for a track MediaLayer plays, its audio hash, made as the
// catalog's audio_sha256 is, so a track can be found in the library
// however it is tagged.
//
//	mlinventory -out ~/Desktop/inventory.tsv /Volumes/Disk/Music
package main

import (
	"context"
	"encoding/csv"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/walk"

	"github.com/stamler/medialayer/internal/core"
	"github.com/stamler/medialayer/internal/index"
	"github.com/stamler/medialayer/internal/readonly"
)

func main() {
	out := flag.String("out", "", "the .tsv file to write")
	workers := flag.Int("workers", 2, "files read at once")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: mlinventory -out inventory.tsv [-workers n] folder")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *out == "" || flag.NArg() != 1 || *workers < 1 {
		flag.Usage()
		os.Exit(2)
	}
	dir := flag.Arg(0)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		fail(fmt.Errorf("%s is not a folder", dir))
	}
	fail(outside(*out, dir))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	go func() { <-ctx.Done(); stop() }() // a second Ctrl-C quits at once
	fs.GetConfig(ctx).LogLevel = fs.LogLevelNotice

	f, err := fs.NewFs(ctx, dir)
	fail(err)
	f = readonly.Wrap(f)
	var objs []fs.Object
	fail(walk.ListR(ctx, f, "", true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			if o, ok := e.(fs.Object); ok && !systemFile(o.Remote()) {
				objs = append(objs, o)
			}
		}
		return nil
	}))
	sort.Slice(objs, func(i, j int) bool { return objs[i].Remote() < objs[j].Remote() })
	var total int64
	for _, o := range objs {
		total += o.Size()
	}
	fmt.Fprintf(os.Stderr, "%d files, %.1f GB\n", len(objs), float64(total)/(1<<30))

	entries := make([]core.InventoryEntry, len(objs))
	work := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var done int
	var read int64
	start, last := time.Now(), time.Now()
	for range *workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				entries[i] = core.InventoryFile(ctx, objs[i])
				mu.Lock()
				done++
				read += objs[i].Size()
				if time.Since(last) > 10*time.Second || done == len(objs) {
					last = time.Now()
					fmt.Fprintf(os.Stderr, "  %d/%d files, %.1f/%.1f GB, %s\n", done, len(objs),
						float64(read)/(1<<30), float64(total)/(1<<30), time.Since(start).Round(time.Second))
				}
				mu.Unlock()
			}
		}()
	}
	for i := range objs {
		select {
		case work <- i:
		case <-ctx.Done():
		}
	}
	close(work)
	wg.Wait()
	if ctx.Err() != nil {
		fail(fmt.Errorf("stopped before every file was read; nothing written"))
	}
	fail(write(ctx, *out, objs, entries))
	failed := 0
	for _, e := range entries {
		if e.Err != "" {
			failed++
		}
	}
	fmt.Fprintf(os.Stderr, "Wrote %s: %d files, %d with something unread (see the error column).\n", *out, len(objs), failed)
}

var columns = []string{"path", "size", "modified", "sha256", "audio_sha256", "format", "codec",
	"sample_rate", "bit_depth", "channels", "duration_s", "artist", "album_artist", "album",
	"disc", "track", "title", "error"}

func write(ctx context.Context, name string, objs []fs.Object, entries []core.InventoryEntry) error {
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	// Quoted where a value needs it, as spreadsheets and pandas read a
	// TSV: a title can start with a quote.
	w := csv.NewWriter(f)
	w.Comma = '\t'
	head := append([]string(nil), columns...)
	head[4] = "audio_sha256_v" + index.AudioHashVersion // as the catalog makes it
	err = w.Write(head)
	for i, e := range entries {
		if err != nil {
			break
		}
		o := objs[i]
		row := []string{o.Remote(), strconv.FormatInt(o.Size(), 10), o.ModTime(ctx).UTC().Format(time.RFC3339),
			hex.EncodeToString(e.FileSHA256), hex.EncodeToString(e.AudioSHA256), e.Format, e.Codec}
		if in := e.Info; in != nil {
			tag := func(k string) string {
				var vs []string
				for _, t := range in.Tags {
					if t.Key == k {
						vs = append(vs, t.Value)
					}
				}
				return strings.Join(vs, "; ")
			}
			num := func(n int) string {
				if n == 0 {
					return ""
				}
				return strconv.Itoa(n)
			}
			dur := ""
			if in.DurationMS > 0 {
				dur = strconv.FormatFloat(float64(in.DurationMS)/1000, 'f', 3, 64)
			}
			row = append(row, num(in.SampleRate), num(in.BitDepth), num(in.Channels), dur,
				tag("ARTIST"), tag("ALBUMARTIST"), tag("ALBUM"), tag("DISCNUMBER"), tag("TRACKNUMBER"), tag("TITLE"))
		} else {
			row = append(row, "", "", "", "", "", "", "", "", "", "")
		}
		row = append(row, e.Err)
		for j, v := range row {
			row[j] = clean(v)
		}
		err = w.Write(row)
	}
	if w.Flush(); err == nil {
		err = w.Error()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// clean keeps a value on one line.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
}

// systemFile reports files an operating system leaves in folders.
func systemFile(p string) bool {
	base := path.Base(p)
	return base == ".DS_Store" || base == "Thumbs.db" || base == "desktop.ini" || strings.HasPrefix(base, "._")
}

// outside refuses an output file inside the folder read, whatever the
// case or links of its path.
func outside(out, dir string) error {
	o, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	for d := filepath.Dir(o); ; d = filepath.Dir(d) {
		if di, err := os.Stat(d); err == nil && os.SameFile(fi, di) {
			return fmt.Errorf("-out %s is inside %s; write it somewhere else", out, dir)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "mlinventory:", err)
		os.Exit(1)
	}
}
