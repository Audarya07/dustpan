// Package env describes the machine environment the tool runs in.
package env

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"time"
)

// AppName is the only place the product name lives.
const AppName = "dustpan"

// Version is set via -ldflags "-X .../internal/env.Version=...".
// Use VersionString to read it.
var Version = "dev"

// VersionString returns the build's version: the -ldflags value if one was
// set, otherwise the module version Go records for `go install ...@vX.Y.Z`,
// otherwise "dev".
func VersionString() string {
	bi, ok := debug.ReadBuildInfo()
	return versionFrom(Version, bi, ok)
}

func versionFrom(ldflag string, bi *debug.BuildInfo, ok bool) string {
	if ldflag != "" && ldflag != "dev" {
		return ldflag
	}
	if ok && bi != nil {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

// Env holds the locations and clock the rest of the program depends on.
type Env struct {
	Home      string
	StateDir  string
	ConfigDir string
	TmpDirs   []string
	JobDir    string
	// ClaudeDir is Claude Code's config folder: $CLAUDE_CONFIG_DIR when set,
	// otherwise ~/.claude. Read it with Claude(), which handles the zero value.
	ClaudeDir string
	UID       int
	Now       func() time.Time
}

// FromOS builds an Env from the process environment.
func FromOS() Env {
	home, _ := os.UserHomeDir()
	e := Env{
		Home:      home,
		StateDir:  xdgDir("XDG_STATE_HOME", filepath.Join(home, ".local", "state")),
		ConfigDir: xdgDir("XDG_CONFIG_HOME", filepath.Join(home, ".config")),
		JobDir:    os.Getenv("CLAUDE_JOB_DIR"),
		ClaudeDir: claudeDir(home, os.Getenv("CLAUDE_CONFIG_DIR")),
		UID:       os.Getuid(),
		Now:       time.Now,
	}
	seen := map[string]bool{}
	for _, d := range []string{"/tmp", os.Getenv("TMPDIR")} {
		if d == "" {
			continue
		}
		r, err := filepath.EvalSymlinks(d)
		if err != nil {
			continue
		}
		r = filepath.Clean(r)
		if !seen[r] {
			seen[r] = true
			e.TmpDirs = append(e.TmpDirs, r)
		}
	}
	return e
}

// claudeDir returns Claude Code's config folder for the given
// CLAUDE_CONFIG_DIR value: a leading "~" is expanded and a relative or empty
// value falls back to ~/.claude.
func claudeDir(home, v string) string {
	switch {
	case v == "~":
		v = home
	case len(v) > 1 && v[:2] == "~/":
		v = filepath.Join(home, v[2:])
	}
	if v == "" || !filepath.IsAbs(v) {
		return filepath.Join(home, ".claude")
	}
	return filepath.Clean(v)
}

// Claude returns Claude Code's config folder (see ClaudeDir).
func (e Env) Claude() string {
	if e.ClaudeDir != "" {
		return e.ClaudeDir
	}
	return filepath.Join(e.Home, ".claude")
}

func xdgDir(key, fallback string) string {
	base := os.Getenv(key)
	if base == "" {
		base = fallback
	}
	return filepath.Join(base, AppName)
}

// EnsureStateDir creates the state directory with mode 0700.
func (e Env) EnsureStateDir() error {
	return os.MkdirAll(e.StateDir, 0o700)
}

// CanonParent canonicalizes the parent directory of path and appends the
// final component unchanged, so the item itself is never dereferenced: a
// symlink stays a symlink rather than becoming its target.
func (e Env) CanonParent(path string) string {
	p := filepath.Clean(path)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if p == "/" {
		return p
	}
	return filepath.Join(e.Canon(filepath.Dir(p)), filepath.Base(p))
}

// Canon returns the cleaned absolute path with symlinks resolved on its
// longest existing ancestor; the non-existing remainder is appended
// unchanged. It never fails: if nothing resolves it returns the cleaned path.
func (Env) Canon(path string) string {
	p := filepath.Clean(path)
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	rest := ""
	cur := p
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}
