// Package confedit applies edits to a live config file safely enough that a
// web form may drive them.
//
// The files it writes hold every bearer key and every channel credential the
// hub has, and an operator edits the same files by hand over SSH. So an edit
// has to survive three things that a naive read-modify-write does not: a
// concurrent hand-edit (lost update), a concurrent second request (torn
// state), and power loss between rename and writeback (a zero-length keys
// file, which is every caller unauthenticated).
package confedit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrConflict means the file changed between being read and being written —
// almost always an operator editing over SSH while the page was open.
var ErrConflict = errors.New("the file changed since this page was loaded")

// tempPrefix marks this package's temp files so a crashed write can be swept
// up later. They are short-lived but contain credentials, so they must not be
// left to accumulate invisibly in the config directory.
const tempPrefix = ".hubbub-edit-"

// Validator parses a candidate file and returns the loader's own error. The
// real loader is passed in rather than reimplemented, so a file this package
// accepts is by construction a file the hub can load.
type Validator func(src []byte, name string) error

// File is one editable config file.
type File struct {
	Path     string
	Validate Validator

	// mu serialises read-modify-write within this process. The ETag alone
	// leaves a window between re-reading and renaming, which two concurrent
	// requests can both pass through.
	mu sync.Mutex
}

// Read returns the file's current bytes and an ETag over them.
//
// The ETag is a content hash, not an mtime, for the same reason the config
// watcher compares content: two writes inside one filesystem timestamp tick are
// precisely the racing case an optimistic check has to catch.
func (f *File) Read() (src []byte, etag string, err error) {
	src, err = os.ReadFile(f.Path)
	if err != nil {
		return nil, "", err
	}
	return src, ETag(src), nil
}

// ETag hashes file content.
func ETag(src []byte) string {
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:8])
}

// Edit transforms the current file bytes into the intended new ones.
type Edit func(src []byte) ([]byte, error)

// Apply runs an edit under the whole safety pipeline and returns what was
// written.
//
// Pass the ETag the page was rendered from. An empty one matches no file, so an
// edit that lost its ETag on the way is a conflict and not a pass.
func (f *File) Apply(etag string, edit Edit) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// The rename has to land on the file itself. On a link it would put a plain file
	// in its place, and what the link led to, in a repository say, would go stale
	// unnoticed.
	real, err := filepath.EvalSymlinks(f.Path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Path, err)
	}
	_, out, err := f.Preview(etag, edit)
	if err != nil {
		return nil, err
	}

	tmp, err := stage(real, out)
	if err != nil {
		return nil, err
	}
	// Removed on every failure path below; the successful rename makes it a no-op.
	defer os.Remove(tmp)

	// A link that was pointed elsewhere is a conflict, even if both files read the
	// same: the edit would land in one that is no longer in use.
	if now, err := filepath.EvalSymlinks(f.Path); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Path, err)
	} else if now != real {
		return nil, ErrConflict
	}
	// Last look before the rename commits. Everything since the check above —
	// the transform, the loader's validation, a write and two fsyncs — is
	// milliseconds of wall clock during which an operator's SSH edit can land,
	// and the rename would silently overwrite it. README promises the hand-edit
	// wins, so the check goes as late as it can go.
	//
	// This narrows the window to a single rename; it does not close it. Closing
	// it needs a lock file both this process and a human's $EDITOR respect,
	// which is a bigger contract than the failure it prevents.
	if _, latest, err := f.Read(); err != nil {
		return nil, err
	} else if latest != etag {
		return nil, ErrConflict
	}
	if err := commit(tmp, real); err != nil {
		return nil, err
	}
	return out, nil
}

// Preview is Apply up to the write: it returns the file as it is and as the edit
// would leave it, or the reason Apply would give for refusing. What an operator
// is asked to confirm comes from here, so that they are not asked about an edit
// which is then turned down.
func (f *File) Preview(etag string, edit Edit) (src, out []byte, err error) {
	src, cur, err := f.Read()
	if err != nil {
		return nil, nil, err
	}
	if etag != cur {
		return nil, nil, ErrConflict
	}
	// Never splice into a file that does not currently parse. The store keeps
	// serving the last good config from memory while the file on disk is
	// broken, so the dashboard can otherwise look healthy while editing
	// rubble.
	if err := f.Validate(src, f.Path); err != nil {
		return nil, nil, fmt.Errorf("%s does not currently parse, so it cannot be edited here — fix it over SSH first: %w", f.Path, err)
	}

	out, err = edit(src)
	if err != nil {
		return nil, nil, err
	}
	// The candidate is validated in memory. Doing it through a temp file
	// would leave a 0600 file full of credentials behind on a crash, and
	// would report errors against a scratch path nobody recognises.
	if err := f.Validate(out, "your edit"); err != nil {
		return nil, nil, err
	}
	return src, out, nil
}

// stage writes the new contents to a temp file beside the real one and flushes
// them, returning the temp path for commit to rename into place.
//
// Split from commit so the caller can take one more look at the file it is about
// to replace: everything expensive happens here, and the rename that cannot be
// undone happens there.
//
// The sync is what makes this durable rather than merely atomic. Rename alone
// means a reader sees the old bytes or the new ones, never a mix — but after a
// power loss the rename can be visible while the data blocks are not, which for
// keys.toml means a zero-length file and every caller suddenly unauthenticated.
func stage(path string, data []byte) (string, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	fail := func(err error) (string, error) {
		tmp.Close()
		os.Remove(name)
		return "", err
	}

	// Inherit the real file's mode rather than trusting CreateTemp's 0600 to
	// match: these files carry credentials and the mode is part of that.
	if fi, err := os.Stat(path); err == nil {
		if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
			return fail(err)
		}
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// commit renames a staged file over the real one and flushes the directory
// entry that now points at it — the second half of the durability the two syncs
// exist for.
//
// Past the rename the edit is on disk. Reporting an error now would tell the
// operator nothing had changed, and would skip telling the config store what was
// written, so a directory sync that fails is logged, not returned.
func commit(tmp, path string) error {
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		slog.Error("config dir sync failed", "file", path, "err", err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// isTemp reports whether a file is named as os.CreateTemp names one for stage: digits
// after the prefix. The directory may be the operator's own, a repository say, and a
// file of theirs that only starts the same way is not ours to delete.
func isTemp(name string) bool {
	digits, ok := strings.CutPrefix(name, tempPrefix)
	return ok && digits != "" && strings.Trim(digits, "0123456789") == ""
}

// SweepTemps removes leftover temp files from a write this package did not
// finish. Called at startup: they hold credentials, and nothing else will ever
// notice them. They lie beside the real file; the directory of a link to it is swept
// too, as that is where they once went.
func SweepTemps(paths ...string) (removed []string) {
	var dirs []string
	for _, p := range paths {
		dirs = append(dirs, filepath.Dir(p))
		if real, err := filepath.EvalSymlinks(p); err == nil {
			dirs = append(dirs, filepath.Dir(real))
		}
	}
	seen := map[string]bool{}
	for _, dir := range dirs {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && isTemp(e.Name()) {
				full := filepath.Join(dir, e.Name())
				if os.Remove(full) == nil {
					removed = append(removed, full)
				}
			}
		}
	}
	return removed
}
