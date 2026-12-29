// Package sandbox wraps a command in the OS sandbox (ADR 0002).
//
//   - Linux: bwrap with its own network namespace. The only ways out are the
//     namespace's unix sockets (proxy, MCP), which `nsctl sandbox-init`
//     exposes inside as 127.0.0.1:3128 and 127.0.0.1:3129. The host's own
//     unix sockets are hidden.
//   - macOS: sandbox-exec with a Seatbelt profile that denies by default and
//     only allows outbound connections to the namespace's own loopback ports
//     and lookups of a few system services.
//
// If the sandbox cannot be set up, Command returns an error. It never falls
// back to running the command without a sandbox.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Inner ports used on Linux, inside the network namespace.
const (
	InnerProxyPort = 3128
	InnerMCPPort   = 3129
	innerDir       = "/tmp/.nsctl"
)

// Spec describes one sandboxed command.
type Spec struct {
	Command []string
	Env     []string
	Workdir string

	// Home, if set, is hidden except for the Readable and Writable paths.
	Home string
	// Readable paths are visible, read-only. Missing ones are skipped.
	Readable []string
	// Writable paths (besides the temporary directory).
	Writable []string
	// DenyRead paths are hidden. The nsctl state directory must be here.
	DenyRead []string
	// ReadFiles are extra files made readable inside, at the same path on
	// macOS and at InnerPath(dst) on Linux. Keys are names, values host paths.
	ReadFiles map[string]string

	// Linux: unix sockets for the proxy and the MCP gateway ("" = none).
	ProxySocket string
	MCPSocket   string
	// macOS: loopback ports for the proxy and the MCP gateway (0 = none).
	ProxyPort int
	MCPPort   int

	// Self is the nsctl binary (Linux only, for sandbox-init).
	Self string

	// hostSockets are socket files to hide (Linux only, set by Command).
	hostSockets []string
}

// Endpoints tells the caller what addresses the sandboxed command sees.
type Endpoints struct {
	Proxy string // host:port, "" if none
	MCP   string // host:port, "" if none
	// Files maps ReadFiles names to the path visible inside.
	Files map[string]string
}

// Plan returns the addresses visible inside the sandbox on goos.
func (s Spec) Plan(goos string) Endpoints {
	e := Endpoints{Files: map[string]string{}}
	switch goos {
	case "linux":
		if s.ProxySocket != "" {
			e.Proxy = "127.0.0.1:" + strconv.Itoa(InnerProxyPort)
		}
		if s.MCPSocket != "" {
			e.MCP = "127.0.0.1:" + strconv.Itoa(InnerMCPPort)
		}
		for name := range s.ReadFiles {
			e.Files[name] = filepath.Join(innerDir, "files", name)
		}
	default:
		if s.ProxyPort != 0 {
			e.Proxy = "127.0.0.1:" + strconv.Itoa(s.ProxyPort)
		}
		if s.MCPPort != 0 {
			e.MCP = "127.0.0.1:" + strconv.Itoa(s.MCPPort)
		}
		for name, p := range s.ReadFiles {
			e.Files[name] = p
		}
	}
	return e
}

// Command returns the command wrapped in the sandbox for this OS.
func Command(s Spec) (*Cmd, error) {
	out := &Cmd{}
	if len(s.Command) == 0 {
		return nil, errors.New("empty command")
	}
	var argv []string
	var err error
	switch runtime.GOOS {
	case "linux":
		if s.hostSockets, err = hostSockets(); err != nil {
			return nil, err
		}
		// Before the arguments are made: a later change is noticed by Start.
		out.sockets = statAll(s.hostSockets)
		argv, out.hidden, err = linuxArgs(s)
		out.initEnd = len(argv) - len(s.Command) - 1 // the "--" before the command
	case "darwin":
		argv, err = DarwinArgs(s)
	default:
		return nil, fmt.Errorf("no sandbox for %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, fmt.Errorf("sandbox tool %s not found (it is required; nsctl never runs without a sandbox): %w", argv[0], err)
	}
	out.Cmd = exec.Command(bin, argv[1:]...)
	out.Env = s.Env
	out.Dir = s.Workdir
	return out, nil
}

// LinuxArgs builds the bwrap command line.
func LinuxArgs(s Spec) ([]string, error) {
	a, _, err := linuxArgs(s)
	return a, err
}

// linuxArgs also returns the DenyRead paths that the command line hides.
func linuxArgs(s Spec) (args, hidden []string, err error) {
	if s.Self == "" {
		return nil, nil, errors.New("the nsctl binary (Self) is required on Linux")
	}
	a := []string{
		"bwrap",
		"--die-with-parent", "--new-session",
		"--unshare-net", "--unshare-pid", "--unshare-ipc", "--unshare-uts",
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	}
	var gone []string // already replaced: sockets there need no hiding
	if s.Home != "" {
		home, err := realHome(s.Home)
		if err != nil {
			return nil, nil, err
		}
		a = append(a, "--tmpfs", home)
		gone = append(gone, home)
	}
	for _, r := range s.Readable {
		if _, err := os.Stat(r); err != nil {
			continue
		}
		a = append(a, "--ro-bind", r, r)
	}
	// Before the writable paths, so one declared under /run is still there.
	a = append(a, hideHostSockets(s.hostSockets, s.Writable, gone, s.Readable)...)
	for _, w := range s.Writable {
		if _, err := os.Stat(w); err != nil {
			return nil, nil, fmt.Errorf("writable path %s: %w", w, err)
		}
		a = append(a, "--bind", w, w)
	}
	// Hide last, so a hidden path inside a writable one stays hidden.
	for _, d := range s.DenyRead {
		st, err := os.Stat(d)
		if err != nil {
			continue // nothing to hide
		}
		if st.IsDir() {
			a = append(a, "--tmpfs", d)
		} else {
			a = append(a, "--ro-bind", "/dev/null", d)
		}
		hidden = append(hidden, d)
	}
	a = append(a, "--dir", innerDir, "--ro-bind", s.Self, innerDir+"/nsctl")
	init := []string{innerDir + "/nsctl", "sandbox-init"}
	if s.ProxySocket != "" {
		a = append(a, "--bind", s.ProxySocket, innerDir+"/proxy.sock")
		init = append(init, "--forward", fmt.Sprintf("127.0.0.1:%d=%s/proxy.sock", InnerProxyPort, innerDir))
	}
	if s.MCPSocket != "" {
		a = append(a, "--bind", s.MCPSocket, innerDir+"/mcp.sock")
		init = append(init, "--forward", fmt.Sprintf("127.0.0.1:%d=%s/mcp.sock", InnerMCPPort, innerDir))
	}
	for _, name := range sortedKeys(s.ReadFiles) {
		a = append(a, "--ro-bind", s.ReadFiles[name], filepath.Join(innerDir, "files", name))
	}
	if s.Workdir != "" {
		a = append(a, "--chdir", s.Workdir)
	}
	a = append(a, "--")
	a = append(a, init...)
	a = append(a, "--")
	a = append(a, s.Command...)
	return a, hidden, nil
}

// realHome returns the home directory with links followed, as a path that can
// be hidden.
func realHome(home string) (string, error) {
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", fmt.Errorf("home directory: %w", err)
	}
	if real == "/" {
		return "", errors.New("the home directory is /, so it cannot be hidden; run nsctl as a user with a home directory of its own")
	}
	return real, nil
}

// DarwinArgs builds the sandbox-exec command line.
func DarwinArgs(s Spec) ([]string, error) {
	prof, err := DarwinProfile(s)
	if err != nil {
		return nil, err
	}
	return append([]string{"sandbox-exec", "-p", prof}, s.Command...), nil
}

// darwinServices are the Mach services a sandboxed process may talk to. They
// run outside the sandbox, so each one must be unable to start programs, hand
// out secrets or connect to the network for the caller. Left out on purpose:
//   - launchservicesd, lsd, Apple events: start or drive other programs
//   - SecurityServer, securityd: Keychain items
//   - trustd, ocspd: fetch URLs named in a certificate, around the proxy
//   - dnssd, mDNSResponder: DNS queries, around the proxy
//   - pasteboard: the person's clipboard
//   - cfprefsd: other programs' preferences
var darwinServices = []string{
	"com.apple.system.opendirectoryd.libinfo",    // user and group names
	"com.apple.system.opendirectoryd.membership", // group membership
	"com.apple.bsd.dirhelper",                    // the per-user temporary directory
	"com.apple.system.logger",                    // syslog
	"com.apple.logd",                             // os_log
	"com.apple.system.notification_center",       // notify(3), used by libc for time zones
	"com.apple.SystemConfiguration.configd",      // network settings; some HTTP clients crash without it
	"com.apple.FSEvents",                         // file watching
}

// DarwinProfile builds the Seatbelt profile. It denies by default, so what a
// new macOS adds is denied too.
func DarwinProfile(s Spec) (string, error) {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("(version 1)")
	w("(deny default)")
	w(";; the agent's own processes")
	w("(allow process-exec process-fork)")
	w("(allow signal (target same-sandbox))")
	w("(allow process-info* (target same-sandbox))")
	w("(allow sysctl-read)")
	w("(allow ipc-posix-shm* ipc-posix-sem*)")
	w(";; files: readable unless hidden below")
	w("(allow file-read* file-map-executable)")
	if s.Home != "" {
		if err := darwinHideHome(w, s); err != nil {
			return "", err
		}
	}
	w(`(allow file-ioctl (literal "/dev/null") (literal "/dev/tty") (literal "/dev/dtracehelper") (regex #"^/dev/ttys[0-9]+$"))`)
	w(";; system services: only these (ADR 0010)")
	w("(allow mach-lookup")
	for _, n := range darwinServices {
		w("  (global-name %q)", n)
	}
	w(")")
	w(";; network: only this namespace's own loopback ports")
	w("(deny network*)")
	w(`(allow network-bind (local ip "localhost:*"))`)
	w(`(allow network-inbound (local ip "localhost:*"))`)
	for _, p := range []int{s.ProxyPort, s.MCPPort} {
		if p != 0 {
			w(`(allow network-outbound (remote ip "localhost:%d"))`, p)
		}
	}
	w(";; files: write only where declared")
	w("(deny file-write*)")
	w("(allow file-write*")
	for _, p := range append(append([]string{}, s.Writable...), "/private/tmp", "/private/var/folders") {
		q, err := sbString(p)
		if err != nil {
			return "", err
		}
		w("  (subpath %s)", q)
	}
	w(`  (literal "/dev/null") (literal "/dev/zero") (literal "/dev/tty") (literal "/dev/dtracehelper")`)
	w(`  (regex #"^/dev/ttys[0-9]+$") (regex #"^/dev/fd/[0-9]+$"))`)
	if len(s.DenyRead) > 0 {
		w(";; hidden paths (includes the nsctl state directory)")
		for _, p := range s.DenyRead {
			q, err := sbString(p)
			if err != nil {
				return "", err
			}
			w("(deny file-read* file-write* (subpath %s))", q)
		}
	}
	for _, name := range sortedKeys(s.ReadFiles) {
		q, err := sbString(s.ReadFiles[name])
		if err != nil {
			return "", err
		}
		w("(allow file-read* (literal %s))", q)
	}
	return b.String(), nil
}

// darwinHideHome denies reading HOME except the declared paths. Later rules
// win, so the hidden paths further down still apply to them.
func darwinHideHome(w func(string, ...any), s Spec) error {
	home, err := realHome(s.Home)
	if err != nil {
		return err
	}
	q, err := sbString(home)
	if err != nil {
		return err
	}
	w(";; HOME is hidden except the declared paths")
	w("(deny file-read* (subpath %s))", q)
	up := map[string]bool{} // directories passed on the way: stat only
	for _, p := range append(append([]string{}, s.Readable...), s.Writable...) {
		q, err := sbString(p)
		if err != nil {
			return err
		}
		w("(allow file-read* (subpath %s))", q)
		real := strings.Trim(q, `"`)
		if p != real { // p may itself be a link
			w("(allow file-read* (literal \"%s\"))", p)
		}
		for _, x := range []string{p, real} {
			for d := filepath.Dir(x); within(d, []string{home}); d = filepath.Dir(d) {
				up[d] = true
			}
		}
	}
	for _, f := range s.ReadFiles {
		for d := filepath.Dir(f); within(d, []string{home, s.Home}); d = filepath.Dir(d) {
			up[d] = true
		}
	}
	up[home], up[filepath.Clean(s.Home)] = true, true
	dirs := make([]string, 0, len(up))
	for d := range up {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		if strings.ContainsAny(d, "\"\\\n\r\x00") {
			return fmt.Errorf("path %q has characters not allowed in a sandbox profile", d)
		}
		w("(allow file-read-metadata (literal \"%s\"))", d)
	}
	return nil
}

func sbString(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute", p)
	}
	if strings.ContainsAny(p, "\"\\\n\r\x00") {
		return "", fmt.Errorf("path %q has characters not allowed in a sandbox profile", p)
	}
	// /tmp and /var are symlinks on macOS; the profile needs real paths.
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return `"` + p + `"`, nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
