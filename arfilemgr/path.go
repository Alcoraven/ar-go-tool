package arfilemgr

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/alcoraven/ar-go-tool/artracer"
)

// ManagedFile identifies a path allocated by NewFile. Its zero value cannot be registered.
type ManagedFile struct {
	fileId   string
	savePath string
}

// Path returns the absolute path to use when writing or cleaning up the file.
func (f *ManagedFile) Path() string {
	return f.savePath
}

// NewFile allocates a path in an existing directory without creating or reserving a file.
// The caller writes and closes the file before registration and owns its cleanup.
func (s *FileService) NewFile(dir, ext string) (*ManagedFile, error) {
	if dir == "" {
		return nil, ErrInvalidDirectory
	}
	absDir, _, err := checkPath(dir, true)
	if err != nil {
		return nil, err
	}
	if ext != "" && (!strings.HasPrefix(ext, ".") || strings.HasSuffix(ext, ".") ||
		strings.HasSuffix(ext, " ") || strings.Contains(ext, "..") ||
		strings.ContainsAny(ext, `/\:*?"<>|`) || strings.IndexFunc(ext, unicode.IsControl) >= 0) {
		return nil, ErrInvalidExtension
	}
	id := artracer.GetUniqueTraceId()
	return &ManagedFile{fileId: id, savePath: filepath.Join(absDir, id+ext)}, nil
}

func (f *ManagedFile) validatedPath() (string, error) {
	if f == nil || f.fileId == "" || !filepath.IsAbs(f.savePath) {
		return "", ErrInvalidManagedFile
	}
	name := filepath.Base(f.savePath)
	if name != f.fileId && !strings.HasPrefix(name, f.fileId+".") {
		return "", ErrInvalidManagedFile
	}
	path, _, err := checkPath(f.savePath, false)
	return path, err
}

// checkPath checks each component from the root down, before traversing it.
// The caller must still prevent concurrent changes to the directory tree.
func checkPath(path string, directory bool) (string, os.FileInfo, error) {
	if path == "" {
		return "", nil, ErrInvalidManagedFile
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, fmt.Errorf("resolve path: %w: %w", ErrInvalidDirectory, err)
	}
	var parts []string
	for p := abs; ; {
		parts = append(parts, p)
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	var info os.FileInfo
	for i := len(parts) - 1; i >= 0; i-- {
		info, err = os.Lstat(parts[i])
		if err != nil {
			if directory && errors.Is(err, os.ErrNotExist) {
				return "", nil, fmt.Errorf("%w: %w", ErrInvalidDirectory, err)
			}
			return "", nil, fileAccessError(err)
		}
		if isLink(parts[i], info) {
			return "", nil, fmt.Errorf("%w: %s", ErrSymlinkNotAllowed, parts[i])
		}
		if i > 0 || directory {
			if !info.IsDir() {
				return "", nil, fmt.Errorf("%w: %s", ErrInvalidDirectory, parts[i])
			}
		} else if !info.Mode().IsRegular() {
			return "", nil, ErrInvalidFileType
		}
	}
	return abs, info, nil
}

func fileAccessError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrFileNotFound, err)
	}
	return fmt.Errorf("%w: %w", ErrFileAccess, err)
}

// Windows junctions can be reported as ModeIrregular instead of ModeSymlink
// in Go 1.23+. Readlink identifies the junction without traversing its target.
func isLink(path string, info os.FileInfo) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if info.Mode()&os.ModeIrregular != 0 {
		_, err := os.Readlink(path)
		return err == nil
	}
	return false
}
