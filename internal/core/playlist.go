package core

import "errors"

// Playlists are kept in this device's Personal Database, in the Personal
// Folder the user picks (personal.go), joined with the files other
// devices keep there. The library's index holds none. Changes are
// serialised by c.playlistMu.

var errNoLibrary = errors.New("no library is open")

// errNoPlaylist is a change to a playlist that no device's file has.
var errNoPlaylist = errors.New("no such playlist")

// CreatePlaylist makes an empty playlist and returns its id.
func (c *Core) CreatePlaylist(name string) (string, error) { return c.createPersonal(name) }

// RenamePlaylist renames a playlist.
func (c *Core) RenamePlaylist(id, name string) error { return c.renamePersonal(id, name) }

// DeletePlaylist deletes a playlist; its files stay in the library.
func (c *Core) DeletePlaylist(id string) error { return c.deletePersonal(id) }

// AddToPlaylist inserts files, by id, before the item at position before
// (negative for the end).
func (c *Core) AddToPlaylist(id string, fileIDs []string, before int) error {
	return c.addPersonal(id, fileIDs, before)
}

// RemoveFromPlaylist removes the items at the given positions.
func (c *Core) RemoveFromPlaylist(id string, positions []int) error {
	return c.removePersonal(id, positions)
}

// MovePlaylistItems moves the items at the given positions to just before
// the item now at position before (negative for the end).
func (c *Core) MovePlaylistItems(id string, positions []int, before int) error {
	return c.movePersonal(id, positions, before)
}

// RemoveMissingFromPlaylist removes the items whose file is missing from
// the library now (the app hides them).
func (c *Core) RemoveMissingFromPlaylist(id string) error { return c.removeMissingPersonal(id) }
