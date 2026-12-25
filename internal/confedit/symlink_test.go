package confedit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, elem ...string) string {
	t.Helper()
	dir := filepath.Join(elem...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeTo(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
}

func wantContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); string(got) != want {
		t.Errorf("%s holds %q, want %q (%v)", path, got, want, err)
	}
}

func wantNoTemps(t *testing.T, root string) {
	t.Helper()
	filepath.WalkDir(root, func(path string, _ os.DirEntry, _ error) error {
		if strings.HasPrefix(filepath.Base(path), tempPrefix) {
			t.Errorf("%s was left behind", path)
		}
		return nil
	})
}

// A config kept in a repository and linked into place is edited there, and stays
// linked.
func TestApplyWritesThroughASymlink(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lay puts the links down for a file at repo/keys.toml, and returns the path
		// the hub is given and the links on it.
		lay func(t *testing.T, root string) (path string, links []string)
	}{
		{"to the file", func(t *testing.T, root string) (string, []string) {
			path := filepath.Join(mkdir(t, root, "etc"), "keys.toml")
			link(t, filepath.Join(root, "repo", "keys.toml"), path)
			return path, []string{path}
		}},
		{"relative, under another name", func(t *testing.T, root string) (string, []string) {
			path := filepath.Join(mkdir(t, root, "etc"), "hub-keys")
			link(t, "../repo/keys.toml", path)
			return path, []string{path}
		}},
		{"to a link", func(t *testing.T, root string) (string, []string) {
			path, middle := filepath.Join(mkdir(t, root, "etc"), "keys.toml"), filepath.Join(mkdir(t, root, "stage"), "current")
			link(t, "../stage/current", path)
			link(t, "../repo/keys.toml", middle)
			return path, []string{path, middle}
		}},
		{"a directory on the path", func(t *testing.T, root string) (string, []string) {
			dir := filepath.Join(root, "etc")
			link(t, "repo", dir)
			return filepath.Join(dir, "keys.toml"), []string{dir}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			real := filepath.Join(mkdir(t, root, "repo"), "keys.toml")
			writeTo(t, real, "a = 1\n")
			path, links := tc.lay(t, root)
			f := &File{Path: path, Validate: tomlish}
			// Nothing is written where only the link is: that directory may be on
			// another file system, which a rename cannot cross.
			linkDir := filepath.Dir(links[0])
			if err := os.Chmod(linkDir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(linkDir, 0o700) })

			out, err := f.Apply(etagOf(t, f), func(src []byte) ([]byte, error) {
				return append(src, "b = 2\n"...), nil
			})
			if err != nil || string(out) != "a = 1\nb = 2\n" {
				t.Fatalf("Apply = %q, %v", out, err)
			}
			wantContent(t, real, "a = 1\nb = 2\n")
			for _, l := range links {
				if fi, err := os.Lstat(l); err != nil || fi.Mode()&os.ModeSymlink == 0 {
					t.Errorf("%s is no longer a link (%v)", l, err)
				}
			}
			if fi, err := os.Lstat(real); err != nil || fi.Mode() != 0o640 {
				t.Errorf("the file is now %v, want -rw-r----- (%v)", fi.Mode(), err)
			}
			wantNoTemps(t, root)
		})
	}
}

// Falling back to the link's own directory would be the stale file again.
func TestApplyIsRefusedWhereTheRealFileCannotBeReplaced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	repo := mkdir(t, root, "repo")
	real, path := filepath.Join(repo, "keys.toml"), filepath.Join(root, "keys.toml")
	writeTo(t, real, "a = 1\n")
	link(t, "repo/keys.toml", path)
	if err := os.Chmod(repo, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(repo, 0o700) })
	f := &File{Path: path, Validate: tomlish}

	_, err := f.Apply(etagOf(t, f), func([]byte) ([]byte, error) { return []byte("a = 2\n"), nil })
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), repo) {
		t.Errorf("Apply = %v, want the directory named that cannot be written to", err)
	}
	wantContent(t, real, "a = 1\n")
	if to, err := os.Readlink(path); to != "repo/keys.toml" {
		t.Errorf("the link leads to %q (%v)", to, err)
	}
	wantNoTemps(t, root)
}

// Whatever changes behind the link while an edit is prepared wins, as it does without
// one: the file, or where the link leads. That holds if both files read the same, as the
// one the edit was made for is then no longer the one in use.
func TestApplyRefusesAChangeBehindTheLink(t *testing.T) {
	const before = "a = 1\n"
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, root string)
		repo   string // what repo/keys.toml holds afterwards
	}{
		{"the file edited", func(t *testing.T, root string) {
			writeTo(t, filepath.Join(root, "repo", "keys.toml"), "a = 3\n")
		}, "a = 3\n"},
		{"the link moved to a file that reads the same", func(t *testing.T, root string) {
			next := filepath.Join(root, "next")
			link(t, "other/keys.toml", next)
			if err := os.Rename(next, filepath.Join(root, "keys.toml")); err != nil {
				t.Fatal(err)
			}
		}, before},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"repo", "other"} {
				writeTo(t, filepath.Join(mkdir(t, root, dir), "keys.toml"), before)
			}
			path := filepath.Join(root, "keys.toml")
			link(t, "repo/keys.toml", path)
			f := &File{Path: path, Validate: tomlish}

			_, err := f.Apply(etagOf(t, f), func([]byte) ([]byte, error) {
				tc.change(t, root)
				return []byte("a = 2\n"), nil
			})
			if !errors.Is(err, ErrConflict) {
				t.Errorf("Apply = %v, want a conflict", err)
			}
			wantContent(t, filepath.Join(root, "repo", "keys.toml"), tc.repo)
			wantContent(t, filepath.Join(root, "other", "keys.toml"), before)
			wantNoTemps(t, root)
		})
	}
}

// With nothing at the end of the link there is nothing to edit, and nothing is made up
// in its place.
func TestApplyLeavesADanglingLinkAlone(t *testing.T) {
	for _, when := range []string{"before", "during"} {
		t.Run(when, func(t *testing.T) {
			root := t.TempDir()
			real, path := filepath.Join(mkdir(t, root, "repo"), "keys.toml"), filepath.Join(root, "keys.toml")
			link(t, "repo/keys.toml", path)
			writeTo(t, real, "a = 1\n")
			f := &File{Path: path, Validate: tomlish}
			etag := etagOf(t, f)
			remove := func() {
				if err := os.Remove(real); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before" {
				remove()
			}
			_, err := f.Apply(etag, func([]byte) ([]byte, error) {
				remove()
				return []byte("a = 2\n"), nil
			})
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Apply = %v, want the missing file named", err)
			}
			if to, err := os.Readlink(path); to != "repo/keys.toml" {
				t.Errorf("the link leads to %q (%v)", to, err)
			}
			if _, err := os.Lstat(real); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a file was made at the end of the link (%v)", err)
			}
			wantNoTemps(t, root)
		})
	}
}

// The system's own words for this name no file.
func TestApplyNamesAPathItCannotResolve(t *testing.T) {
	root := t.TempDir()
	writeTo(t, filepath.Join(root, "etc"), "a file\n")
	f := &File{Path: filepath.Join(root, "etc", "keys.toml"), Validate: tomlish}
	_, err := f.Apply("", func(src []byte) ([]byte, error) { return src, nil })
	if err == nil || !strings.Contains(err.Error(), f.Path) {
		t.Errorf("Apply = %v, want %s named", err, f.Path)
	}
}

// The real file's directory is where a crash leaves its temp file.
func TestSweepTempsLooksBesideTheRealFile(t *testing.T) {
	root := t.TempDir()
	repo := mkdir(t, root, "repo")
	writeTo(t, filepath.Join(repo, "keys.toml"), "a = 1\n")
	path := filepath.Join(mkdir(t, root, "etc"), "keys.toml")
	link(t, "../repo/keys.toml", path)
	dangling := filepath.Join(root, "etc", "channels.toml")
	link(t, "../nowhere/channels.toml", dangling)
	for _, dir := range []string{"etc", "repo"} {
		writeTo(t, filepath.Join(root, dir, tempPrefix+"4294967295"), "secret\n")
	}
	if removed := SweepTemps(path, dangling); len(removed) != 2 {
		t.Errorf("removed %q, want the file in both directories", removed)
	}
	wantNoTemps(t, root)
	wantContent(t, filepath.Join(repo, "keys.toml"), "a = 1\n")
}
