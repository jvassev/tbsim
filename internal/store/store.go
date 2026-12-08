// Package store keeps tbsim's directory tree in SQLite: one row per file or
// directory. Nothing of the tree is a real file, so a mount of 25 million
// blocks costs rows, not inodes.
//
// A row's bytes are either generated (gen = 1: nothing is stored but the eight
// byte seed the block carried) or real (gen = 0: the bytes are in the row).
// Only what did not follow the convention -- Garage's marker, and any block an
// uploader wrote by hand -- is real.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"modernc.org/sqlite"
)

// RootID is the id of the mount's root directory.
const RootID int64 = 1

var (
	// ErrNotFound is returned when no row has that name.
	ErrNotFound = errors.New("store: not found")

	// ErrExists is returned when a name is taken.
	ErrExists = errors.New("store: exists")

	// ErrNotEmpty is returned when a directory still holds something.
	ErrNotEmpty = errors.New("store: directory not empty")

	// ErrIsDir is returned when a file was meant and a directory was found.
	ErrIsDir = errors.New("store: is a directory")

	// ErrNotDir is returned when a directory was meant and a file was found.
	ErrNotDir = errors.New("store: not a directory")

	// ErrLocked is returned when another process holds the tree.
	ErrLocked = errors.New("store: another process holds this file")
)

const schema = `
CREATE TABLE IF NOT EXISTS node (
  id     INTEGER PRIMARY KEY AUTOINCREMENT,
  parent INTEGER NOT NULL,
  name   TEXT    NOT NULL,
  mode   INTEGER NOT NULL,
  size   INTEGER NOT NULL DEFAULT 0,
  mtime  INTEGER NOT NULL,
  gen    INTEGER NOT NULL DEFAULT 0,
  seed   INTEGER NOT NULL DEFAULT 0,
  data   BLOB
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS node_parent_name ON node (parent, name);

CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value INTEGER NOT NULL
) STRICT;

-- Before any row exists, so the triggers below always find them.
INSERT OR IGNORE INTO meta (key, value) VALUES ('bytes', 0), ('files', 0);

-- What df reports, kept by SQLite itself: counted in the same transaction as
-- the change, so it survives a crash and needs no pass over the table.
CREATE TRIGGER IF NOT EXISTS node_added AFTER INSERT ON node BEGIN
  UPDATE meta SET value = value + new.size WHERE key = 'bytes';
  UPDATE meta SET value = value + 1 WHERE key = 'files';
END;

CREATE TRIGGER IF NOT EXISTS node_removed AFTER DELETE ON node BEGIN
  UPDATE meta SET value = value - old.size WHERE key = 'bytes';
  UPDATE meta SET value = value - 1 WHERE key = 'files';
END;

CREATE TRIGGER IF NOT EXISTS node_resized AFTER UPDATE OF size ON node BEGIN
  UPDATE meta SET value = value + new.size - old.size WHERE key = 'bytes';
END;
`

// A Node is one row: a file or a directory.
type Node struct {
	ID     int64
	Parent int64
	Name   string
	Mode   uint32
	Size   int64
	Mtime  int64 // unix nanoseconds
	Gen    bool
	Seed   uint64
}

// IsDir says whether the row is a directory, by the type bits of its mode.
func (n Node) IsDir() bool {
	return n.Mode&0o170000 == 0o040000
}

// Options are what a Store needs beyond its path.
type Options struct {
	// Sync is SQLite's `synchronous`. "off" is the default: a simulator's tree
	// is worth less than the speed of filling it.
	Sync string
}

// A Store is the tree of one mount.
type Store struct {
	db   *sql.DB
	lock *os.File // held open for as long as the tree is

	// SQLite takes one writer at a time. Holding a lock of our own keeps the
	// driver from returning SQLITE_BUSY under a fill.
	mu sync.Mutex
}

// Usage is what df asks for: the bytes every row claims, and how many rows
// there are.
type Usage struct {
	Bytes int64
	Files int64
}

// Open opens or creates the tree at path.
func Open(path string, opts Options) (*Store, error) {
	syncMode := opts.Sync
	if syncMode == "" {
		syncMode = "off"
	}

	dsn := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(wal)&_pragma=synchronous(%s)&_pragma=busy_timeout(30000)&_pragma=foreign_keys(off)",
		path, syncMode,
	)
	// One process at a time: two mounts of one tree would interleave their
	// writes with nothing to say so afterwards.
	lock, err := hold(path)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		lock.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}

	s := &Store{
		db:   db,
		lock: lock,
	}
	if err := s.ensureRoot(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the tree and lets another process have it. Its counters are
// already in it.
func (s *Store) Close() error {
	err := s.db.Close()
	if s.lock != nil {
		s.lock.Close()
		s.lock = nil
	}
	return err
}

// hold takes an exclusive lock beside the tree, for as long as it is open.
func hold(path string) (*os.File, error) {
	name := path + ".lock"
	file, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("%w: %s", ErrLocked, name)
	}
	return file, nil
}

func (s *Store) ensureRoot() error {
	var count int64
	if err := s.db.QueryRow(`SELECT count(*) FROM node WHERE id = ?`, RootID).Scan(&count); err != nil {
		return fmt.Errorf("count root: %w", err)
	}
	if count > 0 {
		return nil
	}

	if _, err := s.db.Exec(
		`INSERT INTO node (id, parent, name, mode, size, mtime, gen) VALUES (?, 0, '', ?, 0, ?, 0)`,
		RootID, 0o040755, time.Now().UnixNano(),
	); err != nil {
		return fmt.Errorf("make root: %w", err)
	}
	return nil
}

// Rescan counts the whole table and writes the counters again. Only a tree the
// triggers did not keep needs it.
func (s *Store) Rescan() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.Exec(
		`INSERT INTO meta (key, value)
		 VALUES ('bytes', (SELECT coalesce(sum(size), 0) FROM node)),
		        ('files', (SELECT count(*) FROM node))
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
	); err != nil {
		return fmt.Errorf("rescan: %w", err)
	}
	return nil
}

// Usage is what the tree holds.
func (s *Store) Usage() (Usage, error) {
	rows, err := s.db.Query(`SELECT key, value FROM meta WHERE key IN ('bytes', 'files')`)
	if err != nil {
		return Usage{}, fmt.Errorf("usage: %w", err)
	}
	defer rows.Close()

	var out Usage
	for rows.Next() {
		var key string
		var value int64
		if err := rows.Scan(&key, &value); err != nil {
			return Usage{}, fmt.Errorf("usage: %w", err)
		}
		switch key {
		case "bytes":
			out.Bytes = value
		case "files":
			out.Files = value
		}
	}
	if err := rows.Err(); err != nil {
		return Usage{}, fmt.Errorf("usage: %w", err)
	}
	return out, nil
}

const columns = `id, parent, name, mode, size, mtime, gen, seed`

func scan(row interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var gen int64
	var seed int64
	if err := row.Scan(&n.ID, &n.Parent, &n.Name, &n.Mode, &n.Size, &n.Mtime, &gen, &seed); err != nil {
		return Node{}, err
	}
	n.Gen = gen != 0
	n.Seed = uint64(seed)
	return n, nil
}

// Get returns one row by id.
func (s *Store) Get(id int64) (Node, error) {
	row := s.db.QueryRow(`SELECT `+columns+` FROM node WHERE id = ?`, id)
	n, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, fmt.Errorf("get %d: %w", id, err)
	}
	return n, nil
}

// Lookup returns the row called name in parent.
func (s *Store) Lookup(parent int64, name string) (Node, error) {
	row := s.db.QueryRow(`SELECT `+columns+` FROM node WHERE parent = ? AND name = ?`, parent, name)
	n, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, fmt.Errorf("lookup %s: %w", name, err)
	}
	return n, nil
}

// Children returns everything in parent.
func (s *Store) Children(parent int64) ([]Node, error) {
	rows, err := s.db.Query(`SELECT `+columns+` FROM node WHERE parent = ? ORDER BY id`, parent)
	if err != nil {
		return nil, fmt.Errorf("children of %d: %w", parent, err)
	}
	defer rows.Close()

	var out []Node
	for rows.Next() {
		n, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("children of %d: %w", parent, err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("children of %d: %w", parent, err)
	}
	return out, nil
}

// Create makes a row in parent. mode carries the file type bits.
func (s *Store) Create(parent int64, name string, mode uint32) (Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UnixNano()
	res, err := s.db.Exec(
		`INSERT INTO node (parent, name, mode, size, mtime, gen) VALUES (?, ?, ?, 0, ?, 0)`,
		parent, name, mode, now,
	)
	if err != nil {
		if isConstraint(err) {
			return Node{}, ErrExists
		}
		return Node{}, fmt.Errorf("create %s: %w", name, err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return Node{}, fmt.Errorf("create %s: %w", name, err)
	}
	return Node{
		ID:     id,
		Parent: parent,
		Name:   name,
		Mode:   mode,
		Mtime:  now,
	}, nil
}

// Remove deletes a row. A directory must be empty.
func (s *Store) Remove(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	if err := s.db.QueryRow(`SELECT count(*) FROM node WHERE parent = ?`, id).Scan(&count); err != nil {
		return fmt.Errorf("remove %d: %w", id, err)
	}
	if count > 0 {
		return ErrNotEmpty
	}

	if _, err := s.db.Exec(`DELETE FROM node WHERE id = ?`, id); err != nil {
		return fmt.Errorf("remove %d: %w", id, err)
	}
	return nil
}

// Rename moves a row, replacing what is already called newName.
func (s *Store) Rename(id int64, newParent int64, newName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("rename %d: %w", id, err)
	}
	defer tx.Rollback()

	source, err := s.getIn(tx, id)
	if err != nil {
		return err
	}

	// Whatever has that name already goes, as rename(2) says -- but only what
	// may: a directory over a file, a file over a directory, and a directory
	// that still holds something are all refused, as they are on a real
	// filesystem. The triggers take the replaced bytes off the total.
	target, err := s.lookupIn(tx, newParent, newName)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil && target.ID != id {
		if target.IsDir() != source.IsDir() {
			if target.IsDir() {
				return ErrIsDir
			}
			return ErrNotDir
		}

		if target.IsDir() {
			var count int64
			if err := tx.QueryRow(`SELECT count(*) FROM node WHERE parent = ?`, target.ID).Scan(&count); err != nil {
				return fmt.Errorf("rename %d: %w", id, err)
			}
			if count > 0 {
				return ErrNotEmpty
			}
		}

		if _, err := tx.Exec(`DELETE FROM node WHERE id = ?`, target.ID); err != nil {
			return fmt.Errorf("rename %d: %w", id, err)
		}
	}

	if _, err := tx.Exec(`UPDATE node SET parent = ?, name = ? WHERE id = ?`, newParent, newName, id); err != nil {
		return fmt.Errorf("rename %d: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("rename %d: %w", id, err)
	}
	return nil
}

// SetSeeded says a row's bytes are the ones seed makes, and how many there
// are. Whatever was stored is dropped.
func (s *Store) SetSeeded(id int64, seed uint64, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.write(id, size, seed, true, nil)
}

// SetData stores a row's real bytes.
func (s *Store) SetData(id int64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.write(id, int64(len(data)), 0, false, data)
}

// SetSize truncates or extends a row whose bytes are its own, filling what it
// grows into with zeros. A generated row cannot grow this way -- no seed makes
// zeros -- so the caller decides what to do with one and calls SetSeeded or
// SetData.
func (s *Store) SetSize(id int64, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	node, err := s.get(id)
	if err != nil {
		return err
	}
	if node.Gen {
		return fmt.Errorf("store: %d is generated, so its size is not set this way", id)
	}

	data, err := s.Data(id)
	if err != nil {
		return err
	}
	if int64(len(data)) > size {
		data = data[:size]
	}
	for int64(len(data)) < size {
		data = append(data, 0)
	}
	return s.write(id, size, 0, false, data)
}

// write sets a row's size, how its bytes are made, and the bytes themselves.
// The caller holds the lock.
func (s *Store) write(id int64, size int64, seed uint64, gen bool, data []byte) error {
	flag := 0
	if gen {
		flag = 1
	}
	if _, err := s.db.Exec(
		`UPDATE node SET size = ?, gen = ?, seed = ?, data = ?, mtime = ? WHERE id = ?`,
		size, flag, int64(seed), data, time.Now().UnixNano(), id,
	); err != nil {
		return fmt.Errorf("write %d: %w", id, err)
	}
	return nil
}

// getIn reads a row inside a transaction.
func (s *Store) getIn(tx *sql.Tx, id int64) (Node, error) {
	row := tx.QueryRow(`SELECT `+columns+` FROM node WHERE id = ?`, id)
	n, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, fmt.Errorf("get %d: %w", id, err)
	}
	return n, nil
}

// lookupIn reads a row by name inside a transaction.
func (s *Store) lookupIn(tx *sql.Tx, parent int64, name string) (Node, error) {
	row := tx.QueryRow(`SELECT `+columns+` FROM node WHERE parent = ? AND name = ?`, parent, name)
	n, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, fmt.Errorf("lookup %s: %w", name, err)
	}
	return n, nil
}

func (s *Store) get(id int64) (Node, error) {
	row := s.db.QueryRow(`SELECT `+columns+` FROM node WHERE id = ?`, id)
	n, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, fmt.Errorf("get %d: %w", id, err)
	}
	return n, nil
}

// Data is a row's real bytes; a generated row has none.
func (s *Store) Data(id int64) ([]byte, error) {
	var data []byte
	err := s.db.QueryRow(`SELECT data FROM node WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("data %d: %w", id, err)
	}
	return data, nil
}

// SetMode writes a row's permission bits, keeping its type.
func (s *Store) SetMode(id int64, mode uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.Exec(
		`UPDATE node SET mode = (mode & ~511) | ?, mtime = ? WHERE id = ?`,
		mode&0o777, time.Now().UnixNano(), id,
	); err != nil {
		return fmt.Errorf("set mode %d: %w", id, err)
	}
	return nil
}

// SetMtime writes a row's modification time.
func (s *Store) SetMtime(id int64, mtime int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.Exec(`UPDATE node SET mtime = ? WHERE id = ?`, mtime, id); err != nil {
		return fmt.Errorf("set mtime %d: %w", id, err)
	}
	return nil
}

// sqliteConstraintUnique and sqliteConstraintPrimaryKey are SQLite's extended
// result codes for a name that is taken. Anything else a constraint rejects is
// a fault of ours and must not read as "it exists".
const (
	sqliteConstraintUnique     = 2067
	sqliteConstraintPrimaryKey = 1555
)

func isConstraint(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code()
	return code == sqliteConstraintUnique || code == sqliteConstraintPrimaryKey
}
