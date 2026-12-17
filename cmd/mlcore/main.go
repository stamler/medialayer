// Command mlcore builds MediaLayer's Go core as a C library for the Mac
// app:
//
//	go build -buildmode=c-archive -o libmlcore.a ./cmd/mlcore
//
// The functions below are the whole interface. Strings cross as UTF-8 C
// strings; every returned string is owned by the caller, who frees it
// with MLFree. A NULL return means success where a function returns an
// error message. The core runs inside the app; Swift calls the blocking
// functions (MLConnectGoogleDrive, MLAddGoogleAccount, MLConnectProton,
// MLListFolders) off the main thread.
//
// gomobile will replace this once full Xcode is part of the build.
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
	"unsafe"

	"github.com/stamler/medialayer/internal/core"
)

var (
	mu  sync.Mutex
	lib *core.Core
)

func get() (*core.Core, error) {
	mu.Lock()
	defer mu.Unlock()
	if lib == nil {
		return nil, errors.New("MLInit has not been called")
	}
	return lib, nil
}

func cstr(s string) *C.char { return C.CString(s) }

// errStr returns NULL for nil, else the message.
func errStr(err error) *C.char {
	if err == nil {
		return nil
	}
	return cstr(err.Error())
}

func jsonStr(v any) *C.char {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"error": err.Error()})
	}
	return cstr(string(b))
}

// MLInit opens the core with its files in dataDir, its saved sign-ins
// encrypted with configKey (which the app keeps in the keychain). Call
// it once.
//
//export MLInit
func MLInit(dataDir, configKey *C.char) *C.char {
	mu.Lock()
	defer mu.Unlock()
	if lib != nil {
		return nil
	}
	c, err := core.Open(C.GoString(dataDir), C.GoString(configKey))
	if err != nil {
		return errStr(err)
	}
	lib = c
	return nil
}

// MLStatus returns the core's status as JSON (see core.Status).
//
//export MLStatus
func MLStatus() *C.char {
	c, err := get()
	if err != nil {
		return jsonStr(map[string]string{"error": err.Error()})
	}
	return jsonStr(c.Status())
}

// MLConnectGoogleDrive signs in to Google Drive in the browser. It blocks
// until the user finishes.
//
//export MLConnectGoogleDrive
func MLConnectGoogleDrive() *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.ConnectGoogleDrive(context.Background()))
}

// MLAddGoogleAccount signs in to another Google account, for a
// secondary, in the browser. It blocks until the user finishes and
// returns {"remote": "..."} or {"error": "..."}.
//
//export MLAddGoogleAccount
func MLAddGoogleAccount() *C.char {
	c, err := get()
	if err == nil {
		var remote string
		if remote, err = c.AddGoogleAccount(context.Background()); err == nil {
			return jsonStr(map[string]string{"remote": remote})
		}
	}
	return jsonStr(map[string]string{"error": err.Error()})
}

// MLConnectProton signs in to Proton Drive with a username, password,
// mailbox password, 2FA code and security key PIN (the last three may be
// empty). It blocks
// until Proton answers and returns {"remote": "..."} or {"error": "..."},
// with "need": "2fa", "mailbox" or "pin" (the security key's) when the
// sign-in needs that too, and "or": "2fa" when a 2FA code would do
// instead of the PIN. An
// account with a security key signs in with the key plugged in when no
// code is given (see MLProtonKeyWaiting).
//
//export MLConnectProton
func MLConnectProton(user, password, mailbox, code, pin *C.char) *C.char {
	c, err := get()
	if err == nil {
		var remote string
		remote, err = c.ConnectProton(context.Background(), C.GoString(user), C.GoString(password), C.GoString(mailbox), C.GoString(code), C.GoString(pin))
		if err == nil {
			return jsonStr(map[string]string{"remote": remote})
		}
	}
	out := map[string]string{"error": err.Error()}
	switch {
	case errors.Is(err, core.ErrProtonNeedsPIN):
		out["need"] = "pin"
		if errors.Is(err, core.ErrProtonNeeds2FA) {
			out["or"] = "2fa" // a code would do instead
		}
	case errors.Is(err, core.ErrProtonNeeds2FA):
		out["need"] = "2fa"
	case errors.Is(err, core.ErrProtonNeedsMailbox):
		out["need"] = "mailbox"
	}
	return jsonStr(out)
}

// MLProtonKeyWaiting returns what MLConnectProton waits for a security
// key's touch for: 0 nothing, 1 the touch that picks the key (before its
// PIN), 2 the touch that signs in.
//
//export MLProtonKeyWaiting
func MLProtonKeyWaiting() C.int {
	if c, err := get(); err == nil {
		return C.int(c.ProtonKeyWaiting())
	}
	return 0
}

// MLCancelProtonSignIn gives up the MLConnectProton call under way,
// which then returns an error.
//
//export MLCancelProtonSignIn
func MLCancelProtonSignIn() {
	if c, err := get(); err == nil {
		c.CancelProtonSignIn()
	}
}

// MLAddSMBServer connects to an SMB server (port 0 for 445), checking
// the user name and password by listing its shares, and returns
// {"remote": "..."} or {"error": "..."}. The core keeps the password in
// memory only: the app saves it in the keychain, and gives it again at
// each launch with MLSetSMBPassword.
//
//export MLAddSMBServer
func MLAddSMBServer(host *C.char, port C.int, user, domain, password *C.char) *C.char {
	c, err := get()
	if err == nil {
		var remote string
		remote, err = c.AddSMBServer(context.Background(), C.GoString(host), int(port), C.GoString(user), C.GoString(domain), C.GoString(password))
		if err == nil {
			return jsonStr(map[string]string{"remote": remote})
		}
	}
	return jsonStr(map[string]string{"error": err.Error()})
}

// MLSetSMBPassword gives the core an SMB remote's password for this
// session (an empty one forgets it).
//
//export MLSetSMBPassword
func MLSetSMBPassword(remote, password *C.char) {
	if c, err := get(); err == nil {
		c.SetSMBPassword(C.GoString(remote), C.GoString(password))
	}
}

// MLListFolders returns {"folders": [...]} or {"error": "..."} for the
// folders inside dir ("" for the top of the drive) on a connected
// account ("" for the primary's).
//
//export MLListFolders
func MLListFolders(remote, dir *C.char) *C.char {
	c, err := get()
	if err == nil {
		var folders []string
		folders, err = c.ListFolders(context.Background(), C.GoString(remote), C.GoString(dir))
		if err == nil {
			if folders == nil {
				folders = []string{}
			}
			return jsonStr(map[string][]string{"folders": folders})
		}
	}
	return jsonStr(map[string]string{"error": err.Error()})
}

// MLSetFolder picks the library folder and starts syncing it.
//
//export MLSetFolder
func MLSetFolder(folder *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.SetFolder(C.GoString(folder)))
}

// MLSetFolderOn picks the library folder on a connected remote (such as
// an SMB server's, with the folder as "share/path") and starts syncing.
//
//export MLSetFolderOn
func MLSetFolderOn(remote, folder *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.SetFolderOn(C.GoString(remote), C.GoString(folder)))
}

// MLAddSecondary adds a folder on a connected account (or, with
// an empty remote, a local folder) as a secondary and starts syncing.
//
//export MLAddSecondary
func MLAddSecondary(remote, folder *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.AddSecondary(C.GoString(remote), C.GoString(folder)))
}

// MLRemoveSecondary stops syncing to a secondary; its files stay.
//
//export MLRemoveSecondary
func MLRemoveSecondary(id *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.RemoveSecondary(C.GoString(id)))
}

// MLApproveChanges lets a secondary that paused on a mass change go
// ahead, and starts a sync.
//
//export MLApproveChanges
func MLApproveChanges(id *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.ApproveChanges(C.GoString(id)))
}

// MLApproveChangesExcept applies an added folder's changes without the
// kinds in skipJSON, a JSON array such as ["trash","import"].
//
//export MLApproveChangesExcept
func MLApproveChangesExcept(id, skipJSON *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var skip []string
	if err := json.Unmarshal([]byte(C.GoString(skipJSON)), &skip); err != nil {
		return errStr(err)
	}
	return errStr(c.ApproveChangesExcept(C.GoString(id), skip))
}

// MLPendingChanges is the last sync's plan for a source, file by file:
// {"changes": [{"list", "path", "to", "reason"}], "plan"}, or {"error"}.
//
//export MLPendingChanges
func MLPendingChanges(id *C.char) *C.char {
	c, err := get()
	if err == nil {
		var changes []core.PendingChange
		var plan int
		if changes, plan, err = c.PendingChanges(C.GoString(id)); err == nil {
			return jsonStr(map[string]any{"changes": changes, "plan": plan})
		}
	}
	return jsonStr(map[string]string{"error": err.Error()})
}

// MLAnswerMoves answers the status's question about moved files: yes
// (non-zero) keeps what was read of them, no reads them again.
//
//export MLAnswerMoves
func MLAnswerMoves(yes C.int) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.AnswerMoves(yes != 0))
}

// MLPromote makes a synced secondary the library's primary.
//
//export MLPromote
func MLPromote(id *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.Promote(C.GoString(id)))
}

// MLMoveSource moves a source's folder (the primary's or a
// secondary's) into the folder into on the same account, named name
// ("" keeps its name), on the provider's servers, and syncs. It returns at once; MLStatus shows
// progress.
//
//export MLMoveSource
func MLMoveSource(id, into, name *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.MoveSource(C.GoString(id), C.GoString(into), C.GoString(name)))
}

// MLStartSync re-reads the library folder: restore, index new and changed
// files, publish. It returns at once; MLStatus shows progress.
//
//export MLStartSync
func MLStartSync() *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.StartSync())
}

// MLSetDebug turns debug logging on (on != 0) or off, and remembers it.
//
//export MLSetDebug
func MLSetDebug(on C.int) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.SetDebug(on != 0))
}

// MLSetTransfers sets how many files a sync copies or imports at once.
//
//export MLSetTransfers
func MLSetTransfers(n C.int) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.SetTransfers(int(n)))
}

// MLPrepare gets ready to stream a file (the selected or next track)
// by looking up its cloud object in the background.
//
//export MLPrepare
func MLPrepare(fileID *C.char) {
	if c, err := get(); err == nil {
		c.Prepare(C.GoString(fileID))
	}
}

// MLCreatePlaylist makes an empty playlist and returns {"id": "..."} or
// {"error": "..."}.
//
//export MLCreatePlaylist
func MLCreatePlaylist(name *C.char) *C.char {
	c, err := get()
	if err == nil {
		var id string
		if id, err = c.CreatePlaylist(C.GoString(name)); err == nil {
			return jsonStr(map[string]string{"id": id})
		}
	}
	return jsonStr(map[string]string{"error": err.Error()})
}

// MLRenamePlaylist renames a playlist.
//
//export MLRenamePlaylist
func MLRenamePlaylist(id, name *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.RenamePlaylist(C.GoString(id), C.GoString(name)))
}

// MLDeletePlaylist deletes a playlist; its tracks stay in the library.
//
//export MLDeletePlaylist
func MLDeletePlaylist(id *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.DeletePlaylist(C.GoString(id)))
}

// MLAddToPlaylist inserts files, given as a JSON array of file ids,
// before the item at position before, or at the end when before is
// negative.
//
//export MLAddToPlaylist
func MLAddToPlaylist(id, fileIDsJSON *C.char, before C.int) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(C.GoString(fileIDsJSON)), &ids); err != nil {
		return errStr(err)
	}
	return errStr(c.AddToPlaylist(C.GoString(id), ids, int(before)))
}

// MLRemoveFromPlaylist removes the items at the positions given as a
// JSON array of numbers.
//
//export MLRemoveFromPlaylist
func MLRemoveFromPlaylist(id, positionsJSON *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var positions []int
	if err := json.Unmarshal([]byte(C.GoString(positionsJSON)), &positions); err != nil {
		return errStr(err)
	}
	return errStr(c.RemoveFromPlaylist(C.GoString(id), positions))
}

// MLMovePlaylistItems moves the items at the positions given as a JSON
// array of numbers to just before the item now at position before, or
// to the end when before is negative.
//
//export MLMovePlaylistItems
func MLMovePlaylistItems(id, positionsJSON *C.char, before C.int) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var positions []int
	if err := json.Unmarshal([]byte(C.GoString(positionsJSON)), &positions); err != nil {
		return errStr(err)
	}
	return errStr(c.MovePlaylistItems(C.GoString(id), positions, int(before)))
}

// MLRemoveMissingFromPlaylist removes the items whose file is missing
// from the library, which the app hides.
//
//export MLRemoveMissingFromPlaylist
func MLRemoveMissingFromPlaylist(id *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.RemoveMissingFromPlaylist(C.GoString(id)))
}

// MLTrash returns the Trash view as a JSON array (see core.TrashEntry),
// as the last sync saw it.
//
//export MLTrash
func MLTrash() *C.char {
	c, err := get()
	if err != nil {
		return jsonStr(map[string]string{"error": err.Error()})
	}
	return jsonStr(c.Trash())
}

// MLDeleteTracks deletes the files given as a JSON array of file ids
// from the library: the sync that starts moves them to every source's
// trash.
//
//export MLDeleteTracks
func MLDeleteTracks(fileIDsJSON *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(C.GoString(fileIDsJSON)), &ids); err != nil {
		return errStr(err)
	}
	return errStr(c.DeleteTracks(ids))
}

// MLSplitTracks splits the files of the tracks given as a JSON array of
// track ids, each a file a cue sheet splits, into a FLAC file per track:
// the sync that starts writes them, then moves each file to every
// source's trash.
//
//export MLSplitTracks
func MLSplitTracks(idsJSON *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(C.GoString(idsJSON)), &ids); err != nil {
		return errStr(err)
	}
	return errStr(c.SplitTracks(ids))
}

// MLRestoreFromTrash puts back the Trash view's entries given as a JSON
// array of their ids.
//
//export MLRestoreFromTrash
func MLRestoreFromTrash(idsJSON *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var ids []int64
	if err := json.Unmarshal([]byte(C.GoString(idsJSON)), &ids); err != nil {
		return errStr(err)
	}
	return errStr(c.RestoreFromTrash(ids))
}

// MLEmptyTrash deletes the Trash view's entries given as a JSON array of
// their ids from every trash, for good. The app asks the user first.
//
//export MLEmptyTrash
func MLEmptyTrash(idsJSON *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	var ids []int64
	if err := json.Unmarshal([]byte(C.GoString(idsJSON)), &ids); err != nil {
		return errStr(err)
	}
	return errStr(c.EmptyTrash(ids))
}

// MLPlaylists returns the playlists of the Personal Folder as JSON:
// {"on": true, "playlists": [{"id", "name", "items": [file ids]}]}, or
// {"on": false} until a Personal Folder is picked, or
// {"on": true, "error": "..."}.
//
//export MLPlaylists
func MLPlaylists() *C.char {
	type reply struct {
		On        bool                    `json:"on"`
		Playlists []core.PersonalPlaylist `json:"playlists"`
		Error     string                  `json:"error,omitempty"`
	}
	c, err := get()
	if err != nil {
		return jsonStr(reply{Error: err.Error()})
	}
	if !c.PersonalOn() {
		return jsonStr(reply{})
	}
	lists, err := c.PersonalPlaylists()
	if err != nil {
		return jsonStr(reply{On: true, Error: err.Error()})
	}
	if lists == nil {
		lists = []core.PersonalPlaylist{}
	}
	return jsonStr(reply{On: true, Playlists: lists})
}

// MLSetPersonalFolder picks the folder that keeps the playlists.
//
//export MLSetPersonalFolder
func MLSetPersonalFolder(dir *C.char) *C.char {
	c, err := get()
	if err != nil {
		return errStr(err)
	}
	return errStr(c.SetPersonalFolder(C.GoString(dir)))
}

// MLActivity returns up to limit entries of the activity log, newest
// first, as JSON (see core.ActivityEntry).
//
//export MLActivity
func MLActivity(limit C.int) *C.char {
	c, err := get()
	if err != nil {
		return jsonStr([]core.ActivityEntry{})
	}
	return jsonStr(c.Activity(int(limit)))
}

// MLQuit gets the core ready for the app to quit, waiting at most
// timeoutMs: it stops the running job, which releases the sync lock so
// that other devices can sync at once, and closes the index. What it
// can't finish in time is left as a force quit leaves it, which the
// next launch handles.
//
//export MLQuit
func MLQuit(timeoutMs C.int) {
	mu.Lock()
	c := lib
	mu.Unlock()
	if c == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Close()
	}()
	select {
	case <-done:
	case <-time.After(time.Duration(timeoutMs) * time.Millisecond):
	}
}

// MLFree frees a string returned by any ML function.
//
//export MLFree
func MLFree(p *C.char) {
	C.free(unsafe.Pointer(p))
}

func main() {}
