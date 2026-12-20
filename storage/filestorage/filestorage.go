package filestorage

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cshum/imagor"
	"github.com/cshum/imagor/imagorpath"
)

// contentMD5Xattr is the extended attribute holding "<md5>:<size>" of a stored file
const contentMD5Xattr = "user.imagor.md5"

var dotFileRegex = regexp.MustCompile("/\\.")

// FileStorage File Storage implements imagor.Storage interface
type FileStorage struct {
	BaseDir         string
	PathPrefix      string
	Blacklists      []*regexp.Regexp
	MkdirPermission os.FileMode
	WritePermission os.FileMode
	SaveErrIfExists bool
	SafeChars       string
	Expiration      time.Duration

	safeChars imagorpath.SafeChars
}

// New creates FileStorage
func New(baseDir string, options ...Option) *FileStorage {
	s := &FileStorage{
		BaseDir:         baseDir,
		PathPrefix:      "/",
		Blacklists:      []*regexp.Regexp{dotFileRegex},
		MkdirPermission: 0755,
		WritePermission: 0666,
	}
	for _, option := range options {
		option(s)
	}
	s.safeChars = imagorpath.NewSafeChars(s.SafeChars)
	return s
}

// Path transforms and validates image key for storage path
func (s *FileStorage) Path(image string) (string, bool) {
	image = "/" + imagorpath.Normalize(image, s.safeChars)
	for _, blacklist := range s.Blacklists {
		if blacklist.MatchString(image) {
			return "", false
		}
	}
	if !strings.HasPrefix(image, s.PathPrefix) {
		return "", false
	}
	return confineJoin(s.BaseDir, strings.TrimPrefix(image, s.PathPrefix))
}

// confineJoin joins the image key with the base directory, rejecting keys
// whose joined path would resolve outside the base directory, so that
// storage paths cannot escape the base directory even when the blacklist
// configuration does not block dot segments or backslash separators.
func confineJoin(baseDir, key string) (string, bool) {
	if imagorpath.HasDotDot(key) {
		return "", false
	}
	p := filepath.Join(baseDir, key)
	if !withinBase(baseDir, p) {
		return "", false
	}
	return p, true
}

// withinBase reports whether path p stays inside baseDir, lexically,
// after both are resolved by filepath join semantics.
func withinBase(baseDir, p string) bool {
	rel, err := filepath.Rel(filepath.Clean(baseDir), p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Get implements imagor.Storage interface
func (s *FileStorage) Get(_ *http.Request, image string) (*imagor.Blob, error) {
	image, ok := s.Path(image)
	if !ok {
		return nil, imagor.ErrInvalid
	}
	blob := imagor.NewBlobFromFile(image, func(stat os.FileInfo) error {
		if s.Expiration > 0 && time.Now().Sub(stat.ModTime()) > s.Expiration {
			return imagor.ErrExpired
		}
		return nil
	})
	if blob.Err() == nil && blob.Stat != nil {
		blob.Stat.ContentMD5 = contentMD5(image, blob.Stat.Size)
	}
	return blob, blob.Err()
}

// contentMD5 returns the hex md5 of the file content from its "<md5>:<size>" attribute
// when the size still matches, otherwise hashes the file and stores the attribute (best effort)
func contentMD5(path string, size int64) string {
	if sum, n, ok := strings.Cut(getContentMD5Xattr(path), ":"); ok &&
		len(sum) == 32 && n == strconv.FormatInt(size, 10) {
		if _, err := hex.DecodeString(sum); err == nil {
			return sum
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	h := md5.New()
	n, err := io.Copy(h, f)
	if err != nil || n != size {
		return ""
	}
	sum := hex.EncodeToString(h.Sum(nil))
	// on the open descriptor: if Put replaced the path meanwhile, the attribute
	// lands on the inode that was hashed, never on the new file
	_ = setContentMD5Fd(f, sum+":"+strconv.FormatInt(n, 10))
	return sum
}

// Put implements imagor.Storage interface
func (s *FileStorage) Put(_ context.Context, image string, blob *imagor.Blob) (err error) {
	image, ok := s.Path(image)
	if !ok {
		return imagor.ErrInvalid
	}
	dir := filepath.Dir(image)
	if err = os.MkdirAll(dir, s.MkdirPermission); err != nil {
		return
	}
	reader, size, err := blob.NewReader()
	if err != nil {
		return err
	}
	defer func() {
		_ = reader.Close()
	}()
	// Written beside the target and renamed, so a reader never sees a partial file.
	perm, replacing := s.WritePermission, false
	if st, statErr := os.Lstat(image); statErr == nil && st.Mode().IsRegular() {
		perm, replacing = st.Mode().Perm(), true
	}
	w, err := createTemp(dir, perm)
	if err != nil {
		return err
	}
	tmp := w.Name()
	if replacing {
		// The umask shapes a new file's mode; an overwrite keeps the file's own.
		if err = os.Chmod(tmp, perm); err != nil {
			return
		}
	}
	defer func() {
		_ = w.Close()
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	h := md5.New()
	n, err := io.Copy(io.MultiWriter(w, h), reader)
	if err != nil {
		return
	}
	if size > 0 && n != size {
		// A short read ends cleanly; only the declared size shows it.
		err = fmt.Errorf("filestorage: truncated write, %d of %d bytes", n, size)
		return
	}
	if err = w.Sync(); err != nil {
		return
	}
	_ = setContentMD5Fd(w, hex.EncodeToString(h.Sum(nil))+":"+strconv.FormatInt(n, 10))
	if err = w.Close(); err != nil {
		return
	}
	if s.SaveErrIfExists {
		err = linkIntoPlace(tmp, image)
		return
	}
	return renameFile(tmp, image)
}

// createTemp creates a dot-prefixed temp file in dir, which the storage
// blacklist already ignores.
func createTemp(dir string, perm os.FileMode) (*os.File, error) {
	for i := 0; i < 100; i++ {
		var rnd [9]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, ".imagor-tmp-"+base64.RawURLEncoding.EncodeToString(rnd[:]))
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("filestorage: cannot create a temporary file in %s", dir)
}

// linkIntoPlace adds the target only if it has none, by link; the fallback is a
// check and a rename, which is not exclusive.
func linkIntoPlace(tmp, image string) error {
	err := os.Link(tmp, image)
	if err == nil {
		_ = os.Remove(tmp)
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, statErr := os.Stat(image); statErr == nil {
		return fs.ErrExist
	}
	return renameFile(tmp, image)
}

// Delete implements imagor.Storage interface
func (s *FileStorage) Delete(_ context.Context, image string) error {
	image, ok := s.Path(image)
	if !ok {
		return imagor.ErrInvalid
	}
	return os.Remove(image)
}

// Stat implements imagor.Storage interface
func (s *FileStorage) Stat(_ context.Context, image string) (stat *imagor.Stat, err error) {
	image, ok := s.Path(image)
	if !ok {
		return nil, imagor.ErrInvalid
	}
	osStat, err := os.Stat(image)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, imagor.ErrNotFound
		}
		return nil, err
	}
	size := osStat.Size()
	modTime := osStat.ModTime()
	return &imagor.Stat{
		Size:         size,
		ModifiedTime: modTime,
	}, nil
}

// NormalizeKey implements imagor.StorageLister. Returns the slash-separated
// path relative to BaseDir for a logical key, using this storage's safeChars,
// blacklists, PathPrefix, and BaseDir confinement.
func (s *FileStorage) NormalizeKey(key string) (string, bool) {
	p, ok := s.Path(key)
	if !ok {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(s.BaseDir), p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// List implements imagor.StorageLister. Reads the parent directory of the
// normalized prefix without following symlinks and confined strictly within BaseDir.
func (s *FileStorage) List(ctx context.Context, prefix string, maxItems int) ([]string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	p, ok := s.Path(prefix)
	if !ok {
		return nil, false, imagor.ErrInvalid
	}
	cleanBase := filepath.Clean(s.BaseDir)
	dir := filepath.Dir(p)
	basePrefix := filepath.Base(p)
	if !withinBase(cleanBase, dir) {
		return nil, false, imagor.ErrInvalid
	}
	dirExists, dirSafe, err := checkDirUnderBase(cleanBase, dir)
	if err != nil {
		return nil, false, err
	}
	if !dirExists || !dirSafe {
		return nil, false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var (
		keys      []string
		truncated bool
	)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if entry.IsDir() {
			continue
		}
		typ := entry.Type()
		if typ&os.ModeSymlink != 0 || !typ.IsRegular() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, basePrefix) {
			continue
		}
		full := filepath.Join(dir, name)
		if !withinBase(cleanBase, full) {
			continue
		}
		fi, lerr := os.Lstat(full)
		if lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		rel, rerr := filepath.Rel(cleanBase, full)
		if rerr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		slashRel := filepath.ToSlash(rel)
		if s.isBlacklisted("/" + slashRel) {
			continue
		}
		if maxItems > 0 && len(keys) >= maxItems {
			truncated = true
			break
		}
		keys = append(keys, slashRel)
	}
	return keys, truncated, nil
}

// DeleteKeys implements imagor.StorageBatchDeleter. Deletes storage-normalized
// keys returned by List without following symlinks and confined strictly within BaseDir.
func (s *FileStorage) DeleteKeys(ctx context.Context, keys []string) (absent map[string]bool, errs map[string]error) {
	absent = make(map[string]bool)
	errs = make(map[string]error)
	cleanBase := filepath.Clean(s.BaseDir)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			errs[key] = err
			continue
		}
		if key == "" || imagorpath.HasDotDot(key) {
			errs[key] = imagor.ErrInvalid
			continue
		}
		full, ok := confineJoin(cleanBase, filepath.FromSlash(key))
		if !ok || !withinBase(cleanBase, full) {
			errs[key] = imagor.ErrInvalid
			continue
		}
		dirExists, dirSafe, err := checkDirUnderBase(cleanBase, filepath.Dir(full))
		if err != nil {
			errs[key] = err
			continue
		}
		if !dirExists {
			absent[key] = true
			continue
		}
		if !dirSafe {
			errs[key] = imagor.ErrInvalid
			continue
		}
		fi, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				absent[key] = true
			} else {
				errs[key] = err
			}
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			errs[key] = imagor.ErrInvalid
			continue
		}
		if err := os.Remove(full); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				absent[key] = true
			} else {
				errs[key] = err
			}
		}
	}
	return absent, errs
}

func (s *FileStorage) isBlacklisted(p string) bool {
	for _, blacklist := range s.Blacklists {
		if blacklist.MatchString(p) {
			return true
		}
	}
	return false
}

// checkDirUnderBase checks that every path component strictly below cleanBase up
// to dir exists as a real directory (not a symlink).
func checkDirUnderBase(cleanBase, dir string) (exists bool, safe bool, err error) {
	rel, err := filepath.Rel(cleanBase, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, false, imagor.ErrInvalid
	}
	if rel == "." {
		fi, err := os.Stat(cleanBase)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, true, nil
			}
			return false, false, err
		}
		return true, fi.IsDir(), nil
	}
	cur := cleanBase
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, true, nil
			}
			return false, false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return true, false, nil
		}
	}
	return true, true, nil
}
