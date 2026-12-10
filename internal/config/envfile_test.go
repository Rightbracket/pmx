package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type envFixture struct {
	t     *testing.T
	root  string
	warns []string
	d     *Discoverer
}

// newEnvFixture builds root/home as $HOME. Git is stubbed out unless a test
// sets GitIgnored back to nil.
func newEnvFixture(t *testing.T) *envFixture {
	t.Helper()
	f := &envFixture{t: t, root: canonical(t.TempDir())}
	f.mkdir("home")
	f.d = NewDiscoverer(f.path("home"), func(m string) { f.warns = append(f.warns, m) })
	f.d.GitIgnored = func(string) (bool, bool) { return false, false }
	return f
}

func (f *envFixture) path(rel string) string { return filepath.Join(f.root, rel) }

func (f *envFixture) mkdir(rel string) string {
	f.t.Helper()
	if err := os.MkdirAll(f.path(rel), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return f.path(rel)
}

func (f *envFixture) write(rel, profile string, mode os.FileMode) string {
	f.t.Helper()
	f.mkdir(filepath.Dir(rel))
	body := "PMX_PROFILE=" + profile + "\nPMX_ACCESS_CODE=pmc_" + profile + "\nPMX_FORMAT=toon\n"
	if err := os.WriteFile(f.path(rel), []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(f.path(rel), mode); err != nil {
		f.t.Fatal(err)
	}
	return f.path(rel)
}

func (f *envFixture) expect(cwd, wantProfile string) *EnvFile {
	f.t.Helper()
	got := f.d.Discover(f.path(cwd))
	switch {
	case wantProfile == "" && got != nil:
		f.t.Fatalf("found %s (profile %q), want nothing", got.Path, got.Profile)
	case wantProfile != "" && got == nil:
		f.t.Fatalf("found nothing, want profile %q (warnings: %v)", wantProfile, f.warns)
	case wantProfile != "" && got.Profile != wantProfile:
		f.t.Fatalf("found profile %q at %s, want %q", got.Profile, got.Path, wantProfile)
	}
	return got
}

func (f *envFixture) expectWarning(substr string) {
	f.t.Helper()
	for _, w := range f.warns {
		if strings.Contains(w, substr) {
			return
		}
	}
	f.t.Fatalf("no warning containing %q in %v", substr, f.warns)
}

// TestDiscover covers the walk and the file checks of DESIGN.md §7.4.
func TestDiscover(t *testing.T) {
	t.Run("file in the working directory", func(t *testing.T) {
		f := newEnvFixture(t)
		want := f.write("home/proj/.pmx.env", "here", 0o600)
		got := f.expect("home/proj", "here")
		if got.Path != want || got.Code != "pmc_here" || got.Format != "toon" {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("walks up to a parent", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("home/proj/.pmx.env", "parent", 0o600)
		f.mkdir("home/proj/a/b/c")
		f.expect("home/proj/a/b/c", "parent")
	})

	t.Run("nearest file wins", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("home/proj/.pmx.env", "outer", 0o600)
		f.write("home/proj/a/.pmx.env", "inner", 0o600)
		f.mkdir("home/proj/a/b")
		f.expect("home/proj/a/b", "inner")
	})

	t.Run("a refused file still ends the walk", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("home/proj/.pmx.env", "outer", 0o600)
		f.write("home/proj/a/.pmx.env", "inner", 0o644)
		f.expect("home/proj/a", "")
		f.expectWarning("too open")
	})

	t.Run("$HOME is the last place looked", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write(".pmx.env", "above-home", 0o600)
		f.mkdir("home/proj")
		f.expect("home/proj", "")
		f.expect("home", "")
	})

	t.Run("file in $HOME itself is used", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("home/.pmx.env", "home", 0o600)
		f.mkdir("home/proj")
		f.expect("home/proj", "home")
	})

	t.Run("outside $HOME the walk continues upward", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("vol/.pmx.env", "vol", 0o600)
		f.mkdir("vol/projects/x")
		f.expect("vol/projects/x", "vol")
	})

	t.Run("stops at a mount boundary", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("mnt/.pmx.env", "other-device", 0o600)
		f.write(".pmx.env", "root", 0o600)
		f.mkdir("mnt/vol/projects/x")
		// Pretend mnt/vol is a mounted volume: everything at or below it is device 2.
		vol := f.path("mnt/vol")
		f.d.DevOf = func(dir string) (uint64, error) {
			if dir == vol || strings.HasPrefix(dir, vol+string(filepath.Separator)) {
				return 2, nil
			}
			return 1, nil
		}
		f.expect("mnt/vol/projects/x", "")
		// A file on the volume itself is still found.
		f.write("mnt/vol/.pmx.env", "on-volume", 0o600)
		f.expect("mnt/vol/projects/x", "on-volume")
	})

	t.Run("stops quietly at an unreadable directory", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root can read everything")
		}
		f := newEnvFixture(t)
		f.write("home/proj/.pmx.env", "outer", 0o600)
		locked := f.mkdir("home/proj/locked")
		f.mkdir("home/proj/locked/inner")
		os.Chmod(locked, 0o000)
		t.Cleanup(func() { os.Chmod(locked, 0o755) })
		f.expect("home/proj/locked/inner", "")
		if len(f.warns) != 0 {
			t.Errorf("expected no warning, got %v", f.warns)
		}
	})

	t.Run("symlink is refused", func(t *testing.T) {
		f := newEnvFixture(t)
		target := f.write("home/elsewhere/real.env", "linked", 0o600)
		f.mkdir("home/proj")
		if err := os.Symlink(target, f.path("home/proj/.pmx.env")); err != nil {
			t.Fatal(err)
		}
		f.expect("home/proj", "")
		f.expectWarning("symlink")
	})

	t.Run("directory named .pmx.env is refused", func(t *testing.T) {
		f := newEnvFixture(t)
		f.mkdir("home/proj/.pmx.env")
		f.expect("home/proj", "")
		f.expectWarning("ignoring")
	})

	for _, mode := range []os.FileMode{0o640, 0o604, 0o660, 0o644, 0o666, 0o610} {
		t.Run("mode "+mode.String()+" is refused", func(t *testing.T) {
			f := newEnvFixture(t)
			f.write("home/proj/.pmx.env", "open", mode)
			f.expect("home/proj", "")
			f.expectWarning("too open")
		})
	}
	for _, mode := range []os.FileMode{0o600, 0o400} {
		t.Run("mode "+mode.String()+" is accepted", func(t *testing.T) {
			f := newEnvFixture(t)
			f.write("home/proj/.pmx.env", "tight", mode)
			f.expect("home/proj", "tight")
		})
	}

	t.Run("file owned by someone else is refused", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("home/proj/.pmx.env", "foreign", 0o600)
		f.d.UID++
		f.expect("home/proj", "")
		f.expectWarning("not owned by you")
	})

	t.Run("unparsable file is refused", func(t *testing.T) {
		f := newEnvFixture(t)
		f.mkdir("home/proj")
		os.WriteFile(f.path("home/proj/.pmx.env"), []byte("PMX_PROFILE=\"unterminated\n"), 0o600)
		f.expect("home/proj", "")
		f.expectWarning("ignoring")
	})

	t.Run("values are not exported to the environment", func(t *testing.T) {
		f := newEnvFixture(t)
		f.write("home/proj/.pmx.env", "quiet", 0o600)
		f.expect("home/proj", "quiet")
		for _, k := range []string{"PMX_PROFILE", "PMX_ACCESS_CODE", "PMX_FORMAT"} {
			if v, ok := os.LookupEnv(k); ok && strings.Contains(v, "quiet") {
				t.Errorf("%s leaked into the environment", k)
			}
		}
	})
}

func TestDiscoverGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	setup := func(t *testing.T, ignore string) *envFixture {
		f := newEnvFixture(t)
		f.d.GitIgnored = nil // use real git
		repo := f.mkdir("home/repo/sub")
		cmd := exec.Command("git", "init", "-q", f.path("home/repo"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		if ignore != "" {
			os.WriteFile(f.path("home/repo/.gitignore"), []byte(ignore+"\n"), 0o644)
		}
		_ = repo
		return f
	}

	t.Run("refused in a work tree when not ignored", func(t *testing.T) {
		f := setup(t, "")
		f.write("home/repo/.pmx.env", "leaky", 0o600)
		f.expect("home/repo/sub", "")
		f.expectWarning("not git-ignored")
	})
	t.Run("accepted in a work tree when ignored", func(t *testing.T) {
		f := setup(t, ".pmx.env")
		f.write("home/repo/.pmx.env", "ignored", 0o600)
		f.expect("home/repo/sub", "ignored")
	})
	t.Run("accepted in a subdirectory when ignored by pattern", func(t *testing.T) {
		f := setup(t, "*.env")
		f.write("home/repo/sub/.pmx.env", "ignored-sub", 0o600)
		f.expect("home/repo/sub", "ignored-sub")
	})
	t.Run("accepted outside any work tree", func(t *testing.T) {
		f := setup(t, "")
		f.write("home/plain/.pmx.env", "plain", 0o600)
		f.expect("home/plain", "plain")
	})
}
