package sandbox

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Unix sockets with a path are reached through the file system, so neither
// the separate network namespace nor a read-only mount stops connect(). A
// host service behind one (docker, the user's systemd or D-Bus, an SSH agent)
// would act for the agent outside the sandbox. See ADR 0010.

// runtimeDirs is where host services keep their sockets. They are replaced by
// empty directories.
var runtimeDirs = []string{"/run", "/var/run"}

// runtimeKeep are paths under runtimeDirs that programs need and that hold no
// sockets (NixOS: the system profile, which PATH points to).
var runtimeKeep = []string{"/run/current-system"}

// hostSockets returns the socket files of the host that are bound now, from
// /proc/net/unix. Sockets bound to a relative path, and ones bound after this
// call, are not found.
func hostSockets() ([]string, error) {
	f, err := os.Open("/proc/net/unix")
	if err != nil {
		return nil, fmt.Errorf("cannot list the host's unix sockets to hide them: %w", err)
	}
	defer f.Close()
	paths, err := parseUnixSockets(f)
	if err != nil {
		return nil, fmt.Errorf("cannot list the host's unix sockets to hide them: %w", err)
	}
	var out []string
	for _, p := range paths {
		// The mount point must be the real path. A path that cannot be
		// resolved (removed, or in a directory this user may not enter)
		// cannot be reached from the sandbox either.
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		if st, err := os.Stat(real); err == nil && st.Mode()&os.ModeSocket != 0 {
			out = append(out, real)
		}
	}
	return out, nil
}

// parseUnixSockets returns the absolute paths in the format of /proc/net/unix:
// seven fields, then the path (which may have spaces) if there is one.
func parseUnixSockets(r io.Reader) ([]string, error) {
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		rest := sc.Text()
		for i := 0; i < 7; i++ {
			rest = strings.TrimLeft(rest, " ")
			_, rest, _ = strings.Cut(rest, " ")
		}
		if strings.HasPrefix(rest, "/") {
			seen[rest] = true
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, sc.Err()
}

// hideHostSockets returns the bwrap arguments that hide the runtime
// directories and the given socket files. Sockets under a writable path stay
// visible: the declaration gives that directory to the namespace.
// So do those in gone (directories already replaced), except under shown.
func hideHostSockets(sockets, writable, gone, shown []string) []string {
	var a, hidden []string
	for _, d := range runtimeDirs {
		real, err := filepath.EvalSymlinks(d)
		if err != nil || within(real, hidden) {
			continue
		}
		hidden = append(hidden, real)
		a = append(a, "--tmpfs", real)
	}
	for _, p := range runtimeKeep {
		if _, err := os.Stat(p); err == nil {
			a = append(a, "--ro-bind", p, p)
		}
	}
	skip := append([]string{"/tmp", "/dev", "/proc"}, hidden...) // already replaced
	for _, w := range writable {
		if real, err := filepath.EvalSymlinks(w); err == nil {
			w = real
		}
		skip = append(skip, w)
	}
	shownReal := make([]string, 0, len(shown))
	for _, p := range shown {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			shownReal = append(shownReal, real)
		}
	}
	for _, s := range sockets {
		if within(s, gone) && !within(s, shownReal) {
			continue
		}
		if !within(s, skip) {
			a = append(a, "--ro-bind", "/dev/null", s)
		}
	}
	return a
}

// within reports whether p is one of dirs or inside one.
func within(p string, dirs []string) bool {
	for _, d := range dirs {
		if rel, err := filepath.Rel(d, p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}
