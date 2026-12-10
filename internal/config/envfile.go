package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/joho/godotenv"
)

// EnvFileName is the per-directory profile file (DESIGN.md §7.4).
const EnvFileName = ".pmx.env"

// EnvFile is the parsed content of a .pmx.env file. Its values are never
// exported into the process environment.
type EnvFile struct {
	Path    string
	Profile string
	Code    string
	Format  string
}

// Discoverer finds the .pmx.env that applies to a working directory.
type Discoverer struct {
	Home string
	UID  uint32
	// Warn receives one line for each file that was found but refused.
	Warn func(msg string)
	// DevOf returns the device ID of a directory. Nil means the real one.
	DevOf func(dir string) (uint64, error)
	// GitIgnored reports whether path is inside a git work tree and, if so,
	// whether git ignores it. Nil means ask git.
	GitIgnored func(path string) (inRepo, ignored bool)
}

// NewDiscoverer returns a Discoverer for the current user.
func NewDiscoverer(home string, warn func(string)) *Discoverer {
	return &Discoverer{Home: home, UID: uint32(os.Getuid()), Warn: warn}
}

func realDevOf(dir string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil
}

// Discover walks from cwd towards the root and returns the first usable
// .pmx.env, or nil.
//
// The walk stops at the first .pmx.env it finds (usable or not), after
// checking $HOME, at the filesystem root, when the parent directory is on
// another device, and at any directory it cannot read.
func (d *Discoverer) Discover(cwd string) *EnvFile {
	devOf := d.DevOf
	if devOf == nil {
		devOf = realDevOf
	}
	dir := canonical(cwd)
	home := canonical(d.Home)
	dev, err := devOf(dir)
	if err != nil {
		return nil
	}
	for {
		path := filepath.Join(dir, EnvFileName)
		_, err := os.Lstat(path)
		switch {
		case err == nil:
			return d.load(path)
		case !errors.Is(err, fs.ErrNotExist):
			return nil // unreadable directory: stop quietly
		}
		if dir == home {
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		pdev, err := devOf(parent)
		if err != nil || pdev != dev {
			return nil
		}
		dir = parent
	}
}

func canonical(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return filepath.Clean(p)
}

func (d *Discoverer) warn(format string, args ...any) {
	if d.Warn != nil {
		d.Warn(fmt.Sprintf(format, args...))
	}
}

// load applies the safety checks and parses the file. A refused file yields
// nil and a warning; it is never partly used.
func (d *Discoverer) load(path string) *EnvFile {
	// O_NOFOLLOW makes the open itself refuse a symlink, and the checks below
	// run on the opened file, so the file can't be swapped between check and read.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			d.warn("ignoring %s: it is a symlink", path)
		} else {
			d.warn("ignoring %s: %v", path, err)
		}
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		d.warn("ignoring %s: %v", path, err)
		return nil
	}
	if !info.Mode().IsRegular() {
		d.warn("ignoring %s: not a regular file", path)
		return nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != d.UID {
		d.warn("ignoring %s: not owned by you", path)
		return nil
	}
	if info.Mode().Perm()&0o077 != 0 {
		d.warn("ignoring %s: mode %04o is too open, run: chmod 600 %s", path, info.Mode().Perm(), path)
		return nil
	}
	gitIgnored := d.GitIgnored
	if gitIgnored == nil {
		gitIgnored = realGitIgnored
	}
	if inRepo, ignored := gitIgnored(path); inRepo && !ignored {
		d.warn("ignoring %s: it is inside a git work tree and not git-ignored, so it could be committed; add %s to .gitignore",
			path, EnvFileName)
		return nil
	}
	vals, err := godotenv.Parse(f)
	if err != nil {
		d.warn("ignoring %s: %v", path, err)
		return nil
	}
	return &EnvFile{Path: path, Profile: vals["PMX_PROFILE"], Code: vals["PMX_ACCESS_CODE"], Format: vals["PMX_FORMAT"]}
}

// realGitIgnored finds an enclosing git work tree by looking for .git and
// asks git whether the file is ignored. If git can't answer, the file counts
// as not ignored, which makes pmx refuse it.
func realGitIgnored(path string) (inRepo, ignored bool) {
	dir := filepath.Dir(path)
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			inRepo = true
			break
		}
		if d == filepath.Dir(d) {
			return false, false
		}
	}
	cmd := exec.Command("git", "-C", dir, "check-ignore", "-q", "--", path)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return true, cmd.Run() == nil
}
