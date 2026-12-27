package disk_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mirceanton/gruntled/internal/disk"
)

func TestRemoveAll(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	root := filepath.Join(t.TempDir(), "root")
	for _, dir := range []string{outside, filepath.Join(root, "read-only", "inside")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink(outside, filepath.Join(root, "link")), os.Chmod(filepath.Join(root, "read-only", "inside"), 0o500),
		os.Chmod(filepath.Join(root, "read-only"), 0)); err != nil {
		t.Fatal(err)
	}
	// This is deeper than any path can say.
	deep, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		name := strings.Repeat("d", 100)
		if err := deep.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		next, err := deep.OpenRoot(name)
		if err := errors.Join(err, deep.Close()); err != nil {
			t.Fatal(err)
		}
		deep = next
	}
	if err := deep.Close(); err != nil {
		t.Fatal(err)
	}
	if err := disk.RemoveAll(t.Context(), root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it is still there: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "file")); err != nil {
		t.Errorf("a link was followed: %v", err)
	}
	if err := disk.RemoveAll(t.Context(), root, nil); err != nil {
		t.Errorf("got error %v for nothing", err)
	}
}

// Someone can leave more directories than can be deleted in time. Each call must get further.
func TestRemoveAllStops(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	for _, name := range []string{"a/b", "c/d", "e/f"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	for ; calls < 10; calls++ {
		ctx, cancel := context.WithCancel(t.Context())
		err := disk.RemoveAll(ctx, root, func(string) error { cancel(); return nil })
		cancel()
		if err == nil {
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Errorf("it stopped %d times, want once for each file but the last", calls)
	}
}

func TestRemoveAllAsksFirst(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := errors.Join(os.Mkdir(root, 0o700), os.WriteFile(filepath.Join(root, "keep"), nil, 0o600), os.WriteFile(filepath.Join(root, "delete"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	var asked []string
	err := disk.RemoveAll(t.Context(), root, func(file string) error {
		asked = append(asked, filepath.Base(file))
		if filepath.Base(file) == "keep" {
			return os.Rename(file, filepath.Join(dir, "kept"))
		}
		return nil
	})
	slices.Sort(asked)
	if _, keptErr := os.Lstat(filepath.Join(dir, "kept")); err != nil || keptErr != nil || !slices.Equal(asked, []string{"delete", "keep"}) {
		t.Errorf("got %v, %v, asked about %v", err, keptErr, asked)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the rest is still there: %v", err)
	}
}

func TestRemoveAllEitherWay(t *testing.T) {
	for name, remove := range map[string]func(dir string) error{
		"by path": func(dir string) error { return disk.RemoveAll(t.Context(), filepath.Join(dir, "old"), nil) },
		"in a root": func(dir string) error {
			root, err := os.OpenRoot(dir)
			if err != nil {
				return err
			}
			defer func() { _ = root.Close() }()
			return disk.RemoveAllIn(root, "old")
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
	if err := disk.RemoveAll(t.Context(), filepath.Join(t.TempDir(), "missing", "old"), nil); err != nil {
		t.Error(err)
	}
}
