package spec

import (
	"path/filepath"
	"strings"
)

// Paths an agent must not be able to write, because what is written there
// runs outside the sandbox or changes the machine for everyone. A path is
// compared without regard to case (macOS file systems ignore it).
var (
	// systemDirs may not be written at all, nor anything inside them.
	systemDirs = []string{
		"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/nix", "/proc", "/sbin", "/sys", "/usr",
		"/Applications", "/Library", "/System", "/private/etc",
	}
	// sharedDirs hold things of many programs or people: only a directory
	// inside them may be given.
	sharedDirs = []string{
		"/home", "/media", "/mnt", "/opt", "/root", "/run", "/srv", "/tmp", "/var", "/var/folders", "/var/tmp",
		"/Users", "/Volumes", "/private", "/private/tmp", "/private/var", "/private/var/folders", "/private/var/tmp",
	}
	// homeStart are files and directories in HOME that a shell, a login or
	// ssh runs or trusts.
	homeStart = []string{
		".ssh", ".gnupg", "bin", ".local/bin", "Library/LaunchAgents",
		".config/systemd", ".config/autostart", ".config/environment.d", ".config/fish",
		".profile", ".bash_profile", ".bash_login", ".bash_logout", ".bashrc",
		".zshenv", ".zprofile", ".zshrc", ".zlogin", ".zlogout",
	}
	// homeShared hold many programs' settings, including the above.
	homeShared = []string{".config", ".local", ".local/share", "Library"}
)

// TooBroad reports whether p is too broad or too sensitive to be writable
// from a sandbox. Symbolic links are followed.
func TooBroad(p, home string) bool {
	for _, p := range pathForms(p) {
		for _, h := range pathForms(home) {
			if inside(h, p) { // HOME itself, or a directory above it
				return true
			}
			for _, d := range homeStart {
				if inside(p, filepath.Join(h, d)) {
					return true
				}
			}
			for _, d := range homeShared {
				if inside(filepath.Join(h, d), p) {
					return true
				}
			}
		}
		for _, d := range systemDirs {
			if inside(p, d) {
				return true
			}
		}
		if IsSharedDir(p) {
			return true
		}
	}
	return false
}

// IsSharedDir reports whether p is a top-level directory used by many
// programs or people, such as /, /tmp or /home.
func IsSharedDir(p string) bool {
	for _, d := range append([]string{"/"}, sharedDirs...) {
		if strings.EqualFold(filepath.Clean(p), d) {
			return true
		}
	}
	return false
}

// pathForms returns p as written and with symbolic links followed.
func pathForms(p string) []string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
		return []string{p, real}
	}
	return []string{p}
}

// inside reports whether p is dir or inside it.
func inside(p, dir string) bool {
	rel, err := filepath.Rel(strings.ToLower(dir), strings.ToLower(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// IsHome reports whether p is HOME or a directory above it.
func IsHome(p, home string) bool {
	for _, p := range pathForms(p) {
		for _, h := range pathForms(home) {
			if inside(h, p) {
				return true
			}
		}
	}
	return false
}
