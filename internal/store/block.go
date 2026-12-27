package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const blockName = "blocked.json"

// Block says why applies are blocked: a state couldn't be saved, or may not have been. It is the content of blocked.json,
// which is private, and stays until someone says that every state was recovered.
type Block struct {
	Schema int       `json:"schema"`
	Since  time.Time `json:"since"`
	// RunID is the run whose private log says more.
	RunID string `json:"run_id"`
	// Units is empty if nobody knows whose state it is.
	Units []string `json:"units"`
	// Dir is the working directory of the apply, and Files holds the states that OpenTofu couldn't save. All are absolute.
	Dir   string   `json:"dir"`
	Files []string `json:"files"`
}

// SaveBlock saves a block in a state directory. If there already is one, it adds to that.
func SaveBlock(state string, block Block) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	old, err := ReadBlock(state)
	if err != nil {
		// It still blocks, so it must not be replaced.
		return err
	}
	if old != nil {
		block.Since, block.RunID = old.Since, old.RunID
		block.Units, block.Files = append(old.Units, block.Units...), append(old.Files, block.Files...)
	}
	block.Schema, block.Since = 1, block.Since.UTC().Truncate(time.Second)
	for _, list := range []*[]string{&block.Units, &block.Files} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	return saveJSON(state, blockName, block)
}

// ReadBlock returns nil if a state directory has no block. After an error, nobody knows whether applies are blocked.
func ReadBlock(state string) (*Block, error) {
	var block Block
	switch err := readJSON(state, blockName, &block); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case block.Schema != 1 || block.Dir == "":
		return nil, errors.New("blocked.json is incomplete or was written by another version of gruntled")
	}
	return &block, nil
}

// ClearBlock deletes the block in a state directory.
func ClearBlock(state string) error {
	return os.Remove(filepath.Join(state, blockName))
}
