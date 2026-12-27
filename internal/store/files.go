package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// maxJSON is the largest JSON file that is read. A summary has a few hundred bytes for each unit.
const maxJSON = 16 << 20

// SaveJSON saves value as a JSON file in dir. Nobody can read half of it, and after an error the old file is still there.
func SaveJSON(dir, name string, value any) error { return saveJSON(dir, name, value) }

// SaveFile is SaveJSON for any other content.
func SaveFile(dir, name string, data []byte) error { return save(dir, name, data) }

// saveJSON saves value as a JSON file in dir. See save.
func saveJSON(dir, name string, value any) error {
	data, err := encode(value)
	if err != nil {
		return err
	}
	return save(dir, name, data)
}

func encode(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	return append(data, '\n'), err
}

// save writes a file in dir. It writes to a temporary name first, so nobody can read half a file. It fails if name leads
// out of dir.
func save(dir, name string, data []byte) (err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}
	temporary := name + ".tmp"
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err == nil {
		err = root.Rename(temporary, name)
	}
	if err != nil {
		return errors.Join(err, root.Remove(temporary))
	}
	return nil
}

// readJSON reads a JSON file in dir. The error is fs.ErrNotExist if there is none. Its text is for readers of the results.
func readJSON(dir, name string, value any) error {
	data, size, err := read(dir, name, 0, maxJSON)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return missing(name)
	case err != nil:
		return undecided(name + " can't be read")
	case size > int64(len(data)):
		return undecided(name + " is too large for this version of gruntled")
	case !json.Valid(data):
		return fmt.Errorf("%s is damaged", name)
	case json.Unmarshal(data, value) != nil:
		return undecided(name + " is damaged or from another version of gruntled")
	}
	return nil
}

// undecided is the error for a file that may be fine, but not now or not for this version.
type undecided string

func (u undecided) Error() string { return string(u) }

// missing is the error for a file that isn't there.
type missing string

func (m missing) Error() string { return string(m) + " is missing" }

func (m missing) Is(target error) bool { return target == fs.ErrNotExist }

// read returns up to most bytes of a file in dir, and the size of the file. With fromEnd, it starts that many bytes before
// the end. It never follows a link out of dir, and never waits for a pipe.
func read(dir, name string, fromEnd int64, most int) (data []byte, size int64, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s isn't a file", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	// The file may have been replaced since, so its size must come from the one that is open.
	if info, err = file.Stat(); err != nil {
		return nil, 0, err
	}
	if fromEnd > 0 && info.Size() > fromEnd {
		if _, err := file.Seek(-fromEnd, io.SeekEnd); err != nil {
			return nil, 0, err
		}
	}
	data, err = io.ReadAll(io.LimitReader(file, int64(most)))
	return data, info.Size(), err
}
