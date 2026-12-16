// Package shellfs extracts an embedded UI tree read-only onto disk, since quickshell needs real paths.
package shellfs

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	hashLen = 16
	// RevFile holds a build-time revision key (8-64 hex chars) that spares each resolution a content hash.
	RevFile = ".dankrev"

	// content mtimes span 2000..2030, a zero stamp would disable qt's cache check
	contentTimeBase = 946684800
	contentTimeSpan = 946684800

	// lockFile serializes extraction and pruning in baseDir across processes.
	lockFile = ".lock"
)

// Extract places fsys under baseDir and returns the extraction's path. It refuses a
// baseDir that another user could have prepared, since a matching revision there
// would be trusted and run.
func Extract(fsys fs.FS, baseDir string) (string, error) {
	if err := secureBaseDir(baseDir); err != nil {
		return "", err
	}

	if key, ok := embeddedRev(fsys); ok {
		return extractKeyed(fsys, baseDir, key)
	}

	hash, err := hashFS(fsys)
	if err != nil {
		return "", fmt.Errorf("hash embedded UI: %w", err)
	}

	target := filepath.Join(baseDir, hash)
	if verify(target, hash) {
		return target, nil
	}
	return materialize(fsys, baseDir, target, func() bool { return verify(target, hash) })
}

func extractKeyed(fsys fs.FS, baseDir, key string) (string, error) {
	target := filepath.Join(baseDir, key)
	reusable := func() bool { return ownedDir(target) && extractedRev(target) == key }
	if reusable() {
		return target, nil
	}
	return materialize(fsys, baseDir, target, reusable)
}

// A filesystem without flock runs unlocked.
func lock(baseDir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(baseDir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open extraction lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	switch err {
	case nil, syscall.ENOLCK, syscall.EOPNOTSUPP, syscall.ENOSYS:
		return func() { f.Close() }, nil
	}
	f.Close()
	return nil, fmt.Errorf("lock extraction: %w", err)
}

func materialize(fsys fs.FS, baseDir, target string, extractedByOther func() bool) (string, error) {
	unlock, err := lock(baseDir)
	if err != nil {
		return "", err
	}
	defer unlock()

	// Another process may have extracted this revision while we waited.
	if extractedByOther() {
		return target, nil
	}
	forceRemoveAll(target)

	tmp, err := os.MkdirTemp(baseDir, ".extract-")
	if err != nil {
		return "", err
	}
	defer forceRemoveAll(tmp)

	if err := os.CopyFS(tmp, fsys); err != nil {
		return "", fmt.Errorf("extract embedded UI: %w", err)
	}
	if err := stampContentTimes(tmp); err != nil {
		return "", fmt.Errorf("extract embedded UI: %w", err)
	}
	if err := makeReadOnly(tmp); err != nil {
		return "", fmt.Errorf("extract embedded UI: %w", err)
	}

	if err := os.Rename(tmp, target); err != nil {
		// A concurrent invocation may have extracted the same revision first.
		if extractedByOther() {
			return target, nil
		}
		if info, statErr := os.Lstat(target); statErr == nil {
			if ownerErr := checkOwner(target, info, uint32(os.Geteuid())); ownerErr != nil {
				return "", ownerErr
			}
		}
		return "", err
	}
	return target, nil
}

func secureBaseDir(baseDir string) error {
	if err := os.MkdirAll(baseDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	uid := uint32(os.Geteuid())

	dir, err := os.OpenFile(baseDir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("%s is not a real directory", baseDir)
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if err := checkOwner(baseDir, info, uid); err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := dir.Chmod(0o700); err != nil {
			return fmt.Errorf("restrict %s to its owner: %w", baseDir, err)
		}
	}

	parent := filepath.Dir(filepath.Clean(baseDir))
	pinfo, err := os.Stat(parent)
	if err != nil {
		return err
	}
	return checkParentDir(parent, pinfo, uid)
}

func checkOwner(path string, info fs.FileInfo, uid uint32) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine the owner of %s", path)
	}
	if st.Uid != uid {
		return fmt.Errorf("%s is owned by uid %d, not the current user (uid %d)", path, st.Uid, uid)
	}
	return nil
}

// A sticky parent (like /tmp) keeps others from renaming baseDir away.
func checkParentDir(path string, info fs.FileInfo, uid uint32) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine the owner of %s", path)
	}
	if st.Uid != uid && st.Uid != 0 {
		return fmt.Errorf("%s is owned by uid %d, not the current user or root", path, st.Uid)
	}
	if info.Mode().Perm()&0o002 != 0 && info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("%s is writable by anyone and not sticky", path)
	}
	return nil
}

func ownedDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && checkOwner(path, info, uint32(os.Geteuid())) == nil
}

// Prune removes previously extracted revisions under baseDir, keeping
// keep. Callers must ensure no running instance still uses the others.
// It waits for an extraction in progress and does nothing when the lock
// can't be taken.
func Prune(baseDir, keep string) {
	unlock, err := lock(baseDir)
	if err != nil {
		return
	}
	defer unlock()

	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		p := filepath.Join(baseDir, entry.Name())
		if !entry.IsDir() || p == keep {
			continue
		}
		forceRemoveAll(p)
	}
}

func embeddedRev(fsys fs.FS) (string, bool) {
	data, err := fs.ReadFile(fsys, RevFile)
	if err != nil {
		return "", false
	}
	key := strings.TrimSpace(string(data))
	if len(key) < 8 || len(key) > 64 {
		return "", false
	}
	for _, c := range key {
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		default:
			return "", false
		}
	}
	return key, true
}

func extractedRev(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, RevFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func verify(dir, hash string) bool {
	if !ownedDir(dir) {
		return false
	}
	got, err := hashFS(os.DirFS(dir))
	return err == nil && got == hash
}

func hashFS(fsys fs.FS) (string, error) {
	h := sha256.New()
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		f, err := fsys.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h.Write([]byte(p))
		h.Write([]byte{0})
		_, err = io.Copy(h, f)
		return err
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:hashLen], nil
}

// quickshell's qml disk cache trusts an entry when the source mtime matches, so
// mtimes derive from content: the same bytes stay cached across reboots and
// re-extractions, different bytes can never match a stale entry.
func stampContentTimes(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		t := contentTime(data)
		return os.Chtimes(p, t, t)
	})
}

func contentTime(data []byte) time.Time {
	sum := sha256.Sum256(data)
	return time.Unix(contentTimeBase+int64(binary.BigEndian.Uint32(sum[:4])%contentTimeSpan), 0)
}

func makeReadOnly(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o555)
		}
		return os.Chmod(p, 0o444)
	})
}

// forceRemoveAll removes a read-only extraction, restoring dir write
// permission first so unlinking succeeds.
func forceRemoveAll(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
	os.RemoveAll(root)
}
