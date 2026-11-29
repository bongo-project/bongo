package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrInvalidDir is wrapped by every refusal of a backup directory.
var ErrInvalidDir = errors.New("invalid backup directory")

func invalidDir(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidDir, fmt.Sprintf(format, args...))
}

// validatedDir is a backup directory that passed validateDir: its resolved
// path and what it was when judged, so openTree can tell it is the same
// directory.
type validatedDir struct {
	path string
	info os.FileInfo
}

// ValidateDir checks a backup directory given by the operator and returns its
// resolved path (symlinks followed), which is the path every later step uses.
// It must be absolute and already clean, must not equal or sit under any of
// the forbidden directories (the data directories of the server) once symlinks
// are resolved, and must be a directory. With create set, a missing directory
// is made with mode 0700, but only after the path has been judged. The
// directory itself must be owned by the server's uid and writable by no one
// else (no group or world write bit), so nobody else can plant files in it.
func ValidateDir(dir string, create bool, forbidden ...string) (string, error) {
	v, err := validateDir(dir, create, forbidden...)
	if err != nil {
		return "", err
	}
	return v.path, nil
}

func validateDir(dir string, create bool, forbidden ...string) (validatedDir, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return validatedDir{}, invalidDir("path must be absolute")
	}
	if strings.ContainsRune(dir, 0) {
		return validatedDir{}, invalidDir("path holds a NUL byte")
	}
	if filepath.Clean(dir) != dir {
		return validatedDir{}, invalidDir("path must be clean (no \"..\", \".\" or doubled separators)")
	}

	// Judge the path before creating anything: resolve the longest existing
	// ancestor, then add the components that do not exist yet (they cannot be
	// symlinks).
	pre, err := resolveExisting(dir)
	if err != nil {
		return validatedDir{}, err
	}
	forb := resolvedForbidden(forbidden)
	if err := checkOutside(pre, forb); err != nil {
		return validatedDir{}, err
	}

	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil { // #nosec G301 -- 0700 is the strictest usable mode
			return validatedDir{}, fmt.Errorf("creating backup directory: %w", err)
		}
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return validatedDir{}, invalidDir("%v", err)
	}
	// Judge again after creation: a path that raced into a symlink is caught.
	if err := checkOutside(resolved, forb); err != nil {
		return validatedDir{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return validatedDir{}, invalidDir("%v", err)
	}
	if !info.IsDir() {
		return validatedDir{}, invalidDir("%s is not a directory", dir)
	}
	if err := checkOwnership(dir, info); err != nil {
		return validatedDir{}, err
	}
	return validatedDir{path: resolved, info: info}, nil
}

// resolveExisting resolves the longest existing ancestor of p with
// EvalSymlinks and appends the rest.
func resolveExisting(p string) (string, error) {
	var tail []string
	cur := p
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", invalidDir("%v", err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", invalidDir("no part of the path exists")
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// resolvedForbidden resolves each forbidden directory that is set; one that
// does not exist yet is compared by its cleaned path.
func resolvedForbidden(dirs []string) []string {
	var out []string
	for _, d := range dirs {
		if d == "" {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		if r, err := resolveExisting(abs); err == nil {
			abs = r
		}
		out = append(out, abs)
	}
	return out
}

func checkOutside(p string, forbidden []string) error {
	for _, f := range forbidden {
		if within(f, p) {
			return invalidDir("%s is inside the server's data directory", p)
		}
	}
	return nil
}

// within reports whether child equals parent or sits below it. It compares
// path elements, never string prefixes, so /data2 is not inside /data.
func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
