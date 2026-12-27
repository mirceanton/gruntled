package disk

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveAll(t *testing.T) {
	for name, remove := range map[string]func(dir string) error{
		"by path": func(dir string) error { return RemoveAll(filepath.Join(dir, "old")) },
		"in a root": func(dir string) error {
			root, err := os.OpenRoot(dir)
			if err != nil {
				return err
			}
			defer func() { _ = root.Close() }()
			return RemoveAllIn(root, "old")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			kept := filepath.Join(outside, "kept")
			readOnly := filepath.Join(dir, "old", "module")
			for _, err := range []error{
				os.WriteFile(kept, nil, 0o600), os.MkdirAll(readOnly, 0o700),
				os.WriteFile(filepath.Join(readOnly, "main.tf"), nil, 0o400), os.Symlink(outside, filepath.Join(readOnly, "link")),
				os.Chmod(readOnly, 0o500), os.Chmod(outside, 0o500),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
			// There is nothing to delete the second time.
			for range 2 {
				if err := remove(dir); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(filepath.Join(dir, "old")); !os.IsNotExist(err) {
					t.Errorf("it is still there: %v", err)
				}
			}
			if _, err := os.Stat(kept); err != nil {
				t.Error(err)
			}
			if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
				t.Errorf("the directory behind a link was changed: %v, %v", info, err)
			}
		})
	}
	if err := RemoveAll(filepath.Join(t.TempDir(), "missing", "old")); err != nil {
		t.Error(err)
	}
}
