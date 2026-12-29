package server

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/imohiyoko/agent/internal/spec"
)

// protectedPath is something of nsctl's own that no agent may write.
type protectedPath struct{ what, path string }

// protected lists what decides an agent's limits: whoever writes one of these
// can lift them.
func (c *Config) protected(set *spec.Set) []protectedPath {
	out := []protectedPath{
		{"the state directory", c.StateDir},
		{"the secrets file", c.SecretsFile},
		{"the declarations", c.NamespacesDir},
	}
	if c.Path != "" {
		out = append(out, protectedPath{"the config file", c.Path})
	}
	if self, err := os.Executable(); err == nil {
		out = append(out, protectedPath{"the nsctl program", self})
	}
	for _, name := range set.Names() { // a declaration may be a link to elsewhere
		out = append(out, protectedPath{"the declarations", set.Namespaces[name].File})
	}
	return out
}

// CheckWritable refuses declarations whose writable paths contain, or are
// inside, something protected.
func CheckWritable(c *Config, set *spec.Set) error {
	for _, name := range set.Names() {
		if err := c.checkWritable(set.Namespaces[name], set); err != nil {
			return err
		}
	}
	return nil
}

// checkWritable checks one namespace. It is also called before each start,
// since an agent can replace a directory inside one of its writable paths
// with a link.
func (c *Config) checkWritable(ns *spec.Namespace, set *spec.Set) error {
	prot := c.protected(set)
	for _, d := range ns.Filesystem.Writable {
		if spec.TooBroad(d, c.Home) {
			return fmt.Errorf("namespace %s: writable path %s is too broad", ns.Name, d)
		}
		for _, p := range prot {
			if p.path != "" && overlaps(d, p.path) {
				return fmt.Errorf("namespace %s: writable path %s overlaps %s (%s)", ns.Name, d, p.what, p.path)
			}
		}
	}
	return nil
}

// overlaps reports whether one of the paths is, or contains, the other, as
// written or with symbolic links followed.
func overlaps(a, b string) bool {
	for _, x := range pathForms(a) {
		for _, y := range pathForms(b) {
			if isInside(x, y) || isInside(y, x) || underSameFile(x, y) || underSameFile(y, x) {
				return true
			}
		}
	}
	return false
}

// pathForms returns the path as written, where the entry itself is (links in
// its parent followed), and where it leads.
func pathForms(p string) []string {
	p = filepath.Clean(p)
	return []string{p, filepath.Join(resolve(filepath.Dir(p)), filepath.Base(p)), resolve(p)}
}

// resolve follows symbolic links in the part of p that exists.
func resolve(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p
	}
	return filepath.Join(resolve(dir), filepath.Base(p))
}

// underSameFile reports whether dir is p or a directory above it, by identity
// rather than by name (names that differ in case on macOS, bind mounts).
func underSameFile(p, dir string) bool {
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for {
		if st, err := os.Stat(p); err == nil && os.SameFile(st, want) {
			return true
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		p = up
	}
}

// secretsDir returns the directory of the secrets file if it can be hidden as
// a whole from ns, or "". On Linux, hiding only the file is not enough: the
// mask is lost when the file is replaced (which is how nsctl secret set and
// editors save it), and a file that does not exist yet cannot be masked.
func (c *Config) secretsDir(ns *spec.Namespace) string {
	dir := filepath.Dir(c.SecretsFile)
	if spec.IsSharedDir(dir) || overlapsHome(dir, c.Home) {
		return ""
	}
	for _, w := range ns.Filesystem.Writable {
		if overlaps(w, dir) {
			return ""
		}
	}
	return dir
}

// overlapsHome reports whether dir is HOME, above it, or one of its
// directories that many programs use.
func overlapsHome(dir, home string) bool {
	for _, d := range []string{home, filepath.Join(home, ".config"), filepath.Join(home, ".local"), filepath.Join(home, ".local/share"), filepath.Join(home, "Library")} {
		for _, x := range pathForms(dir) {
			if isInside(d, x) || isInside(resolve(d), x) {
				return true
			}
		}
	}
	return false
}

// hidden are the paths no process of ns may read, whatever it declares.
func (c *Config) hidden(ns *spec.Namespace, set *spec.Set) []string {
	out := []string{c.PrivateDir()}
	for _, name := range set.Names() { // other namespaces' work, wherever it is
		if name == ns.Name {
			continue
		}
		for _, w := range set.Namespaces[name].Filesystem.Writable {
			if !overlapsAny(w, ns.Filesystem.Writable) {
				out = append(out, w)
			}
		}
	}
	if dir := c.secretsDir(ns); dir != "" {
		out = append(out, dir)
		if real := resolve(c.SecretsFile); !isInside(real, resolve(dir)) {
			out = append(out, real) // the file is a link to elsewhere
		}
		return out
	}
	return append(out, c.SecretsFile)
}

func overlapsAny(p string, others []string) bool {
	for _, o := range others {
		if overlaps(p, o) {
			return true
		}
	}
	return false
}

// commandVisible refuses a command that the sandbox of ns would not find: it
// is under HOME, or leads there, and no declared path shows it.
func (c *Config) commandVisible(ns *spec.Namespace, name string) error {
	path, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("command %s not found", name)
	}
	shown := append(append([]string{}, ns.Filesystem.Readable...), ns.Filesystem.Writable...)
	for _, p := range pathForms(path) {
		if !isInside(p, filepath.Clean(c.Home)) && !isInside(p, resolve(c.Home)) {
			continue
		}
		ok := false
		for _, d := range shown {
			ok = ok || isInside(p, filepath.Clean(d)) || isInside(p, resolve(d))
		}
		if !ok {
			return fmt.Errorf("command %s is in the home directory (%s), which agents cannot see; add its directory to filesystem.readable", name, p)
		}
	}
	return nil
}
