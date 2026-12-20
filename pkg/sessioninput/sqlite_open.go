package sessioninput

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// A checkpointed WAL-mode database can cause SQLite to create sidecars even
// on a mode=ro connection. Use an immutable read for that case. If a copied
// database has a WAL but no SHM, let SQLite rebuild the index in a private
// temporary directory. Live databases with a WAL index use a read transaction.
type sqliteInput struct {
	path      string
	immutable bool
	check     func() error
	close     func()
}

func openSQLiteInput(path string) (sqliteInput, error) {
	state := func(name string) (os.FileInfo, error) {
		i, err := os.Lstat(name)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err == nil && !i.Mode().IsRegular() {
			return nil, fmt.Errorf("SQLite input must be a regular file: %s", name)
		}
		return i, err
	}
	db, err := state(path)
	if err != nil {
		return sqliteInput{}, err
	}
	if db == nil {
		return sqliteInput{}, os.ErrNotExist
	}
	wal, err := state(path + "-wal")
	if err != nil {
		return sqliteInput{}, err
	}
	shm, err := state(path + "-shm")
	if err != nil {
		return sqliteInput{}, err
	}
	// Rollback-journal databases require SQLite's normal locking and hot journal
	// checks; immutable mode is only safe for a stable, checkpointed WAL file.
	f, err := os.Open(path)
	if err != nil {
		return sqliteInput{}, err
	}
	var header [20]byte
	_, err = io.ReadFull(f, header[:])
	_ = f.Close()
	if err != nil {
		return sqliteInput{}, err
	}
	if header[18] != 2 || header[19] != 2 {
		return sqliteInput{path: path, check: func() error { return nil }, close: func() {}}, nil
	}
	check := func() error {
		for name, before := range map[string]os.FileInfo{path: db, path + "-wal": wal} {
			after, err := state(name)
			if err != nil {
				return err
			}
			if before == nil && after == nil {
				continue
			}
			if before == nil || after == nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
				return errors.New("SQLite input changed during snapshot; retry")
			}
		}
		return nil
	}
	input := sqliteInput{path: path, immutable: wal == nil || wal.Size() == 0, check: check, close: func() {}}
	if input.immutable {
		return input, nil
	}
	if shm != nil {
		input.check = func() error { return nil }
		return input, nil
	}
	dir, err := os.MkdirTemp("", "horizon-session-sqlite-")
	if err != nil {
		return sqliteInput{}, err
	}
	input.close = func() { _ = os.RemoveAll(dir) }
	input.path = filepath.Join(dir, "snapshot.db")
	for _, suffix := range []string{"", "-wal"} {
		if err := copySQLiteFile(path+suffix, input.path+suffix); err != nil {
			input.close()
			return sqliteInput{}, err
		}
	}
	if err := check(); err != nil {
		input.close()
		return sqliteInput{}, err
	}
	input.check = func() error { return nil }
	return input, nil
}
func copySQLiteFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	return errors.Join(copyErr, dst.Close())
}
