package server

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/imohiyoko/agent/internal/auth"
	"github.com/imohiyoko/agent/internal/secrets"
	"github.com/imohiyoko/agent/internal/spec"
)

// Doctor checks the machine and the configuration without changing anything
// and without printing secret values. It returns the number of failures.
func Doctor(c *Config, w io.Writer) int {
	fails := 0
	line := func(level, format string, a ...any) {
		if level == "fail" {
			fails++
		}
		fmt.Fprintf(w, "%-4s  %s\n", level, fmt.Sprintf(format, a...))
	}

	// Sandbox.
	switch runtime.GOOS {
	case "linux":
		if p, err := exec.LookPath("bwrap"); err != nil {
			line("fail", "bwrap is not installed (apt install bubblewrap / dnf install bubblewrap)")
		} else {
			out, err := exec.Command(p, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--unshare-net", "true").CombinedOutput() // sandbox-ok: probing bwrap itself
			if err != nil {
				line("fail", "bwrap cannot create namespaces: %s (on Ubuntu 24.04: sysctl kernel.apparmor_restrict_unprivileged_userns=0, or an AppArmor profile for bwrap)", firstLine(out))
			} else {
				line("ok", "bwrap works (%s)", p)
			}
		}
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			line("fail", "sandbox-exec not found")
		} else if out, err := exec.Command("sandbox-exec", "-p", "(version 1)(allow default)", "true").CombinedOutput(); err != nil { // sandbox-ok: probing sandbox-exec itself
			line("fail", "sandbox-exec does not work: %s", firstLine(out))
		} else {
			line("ok", "sandbox-exec works")
		}
	default:
		line("fail", "%s is not supported (macOS and Linux only)", runtime.GOOS)
	}

	// API address.
	if host, _, err := net.SplitHostPort(c.Listen); err != nil {
		line("fail", "listen %q: %v", c.Listen, err)
	} else if ip := net.ParseIP(host); (ip == nil || !ip.IsLoopback()) && host != "localhost" {
		line("warn", "listen %s is not loopback; serve needs -allow-remote and TLS in front", c.Listen)
	} else {
		line("ok", "API listens on %s", c.Listen)
	}

	// State and secrets.
	checkMode := func(p string, want os.FileMode, what string) {
		st, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				line("warn", "%s %s does not exist yet", what, p)
				return
			}
			line("fail", "%s %s: %v", what, p, err)
			return
		}
		if st.Mode().Perm()&^want != 0 {
			line("fail", "%s %s has mode %v; want %v or stricter", what, p, st.Mode().Perm(), want)
			return
		}
		line("ok", "%s %s (%v)", what, p, st.Mode().Perm())
	}
	checkMode(c.PrivateDir(), 0o700, "state")
	checkMode(c.TokensFile(), 0o600, "tokens")
	checkMode(c.SecretsFile, 0o600, "secrets")

	if ts, err := auth.NewStore(c.TokensFile()).List(); err != nil {
		line("fail", "tokens: %v", err)
	} else {
		expired, soon := 0, 0
		now := time.Now()
		for _, t := range ts {
			switch {
			case t.Expired(now):
				expired++
			case t.ExpiresAt != nil && t.ExpiresAt.Before(now.Add(14*24*time.Hour)):
				soon++
			}
		}
		line("ok", "%d token(s)", len(ts))
		if expired > 0 {
			line("warn", "%d expired token(s); remove them with nsctl token revoke", expired)
		}
		if soon > 0 {
			line("warn", "%d token(s) expire within 14 days", soon)
		}
	}

	// Declarations.
	set, err := spec.LoadDir(c.NamespacesDir, c.Home)
	if err != nil {
		line("fail", "namespaces: %v", err)
		return fails
	}
	line("ok", "%d namespace(s) in %s", len(set.Namespaces), c.NamespacesDir)
	src := secrets.File{Path: c.SecretsFile}
	for _, name := range set.Names() {
		ns := set.Namespaces[name]
		var names []string
		for _, cr := range ns.Credentials {
			names = append(names, cr.Secret)
		}
		for _, m := range ns.MCP.Servers {
			for _, v := range m.Env {
				if v.Secret != "" {
					names = append(names, v.Secret)
				}
			}
		}
		sort.Strings(names)
		for _, sn := range names {
			if _, err := src.Get(sn); err != nil {
				line("fail", "%s: secret %s: %v", name, sn, err)
			}
		}
		for _, p := range ns.Filesystem.Readable {
			if _, err := os.Stat(p); err != nil {
				line("warn", "%s: readable path %s does not exist", name, p)
			}
			if spec.IsHome(p, c.Home) {
				line("warn", "%s: readable shows the whole home directory, with every key in it that deny_read does not list", name)
			}
		}
		for _, p := range ns.Filesystem.Writable {
			if _, err := os.Stat(p); err != nil {
				line("fail", "%s: writable path %s does not exist", name, p)
			}
		}
		for _, a := range ns.Agents {
			for _, argv := range [][]string{a.Command, a.Interactive} {
				if len(argv) == 0 {
					continue
				}
				if err := c.commandVisible(ns, argv[0]); err != nil {
					line("fail", "%s: agent %s: %v", name, a.Name, err)
				}
			}
			for _, msg := range routeProblems(ns, &a) {
				line("warn", "%s: agent %s: %s", name, a.Name, msg)
			}
			for _, msg := range claudeAuthProblems(ns, &a) {
				line("warn", "%s: agent %s: %s", name, a.Name, msg)
			}
		}
		for _, m := range ns.MCP.Servers {
			if len(m.Command) == 0 {
				continue // remote server
			}
			if err := c.commandVisible(ns, m.Command[0]); err != nil {
				line("fail", "%s: mcp server %s: %v", name, m.Name, err)
			}
		}
		if err := c.checkWritable(ns, set); err != nil {
			line("fail", "%v", err)
		}
		if runtime.GOOS == "linux" {
			for _, msg := range hidingProblems(c, ns) {
				line("warn", "%s: %s", name, msg)
			}
		}
	}
	if fails == 0 {
		line("ok", "no problems found")
	}
	return fails
}

// hidingProblems finds paths that are hidden only as single files. On Linux
// such a mask is lost when the file is replaced while an agent runs.
func hidingProblems(c *Config, ns *spec.Namespace) []string {
	var out []string
	if c.secretsDir(ns) == "" {
		out = append(out, fmt.Sprintf("secrets_file %s is not in a directory of its own; a running agent could read it after it is changed (move it to a directory that holds nothing else)", c.SecretsFile))
	}
	for _, p := range ns.Filesystem.DenyRead {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			out = append(out, fmt.Sprintf("deny_read %s is a file; a running agent could read it after it is replaced (hide its directory instead)", p))
		}
	}
	return out
}

func isInside(p, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func firstLine(b []byte) string {
	for i, c := range b {
		if c == '\n' {
			return string(b[:i])
		}
	}
	return string(b)
}

// claudeAuthProblems finds Claude Code settings that would not work in a
// namespace: both an API key and a subscription (OAuth) token, or a base URL
// that is not one of the namespace's credential routes.
func claudeAuthProblems(ns *spec.Namespace, a *spec.Agent) []string {
	var out []string
	_, apiKey := a.Env["ANTHROPIC_API_KEY"]
	_, oauth := a.Env["CLAUDE_CODE_OAUTH_TOKEN"]
	if apiKey && oauth {
		out = append(out, "both ANTHROPIC_API_KEY and CLAUDE_CODE_OAUTH_TOKEN are set; Claude Code uses the API key, so set only one")
	}
	base, ok := a.Env["ANTHROPIC_BASE_URL"]
	// Both forms of a route are fine: http://<route>.creds.internal and
	// {creds_url}/<route>.
	if !ok {
		if apiKey || oauth {
			out = append(out, "ANTHROPIC_BASE_URL is not set; set it to http://<route>"+spec.CredsSuffix+" so the proxy adds the real key")
		}
		return out
	}
	if route, ok := baseURLRoute(base); !ok || ns.Credential(route) == nil {
		out = append(out, fmt.Sprintf("ANTHROPIC_BASE_URL %q is not a credential route of this namespace (http://<route>%s)", base, spec.CredsSuffix))
	}
	return out
}

// baseURLRoute returns the route a base URL names, in either form:
// http://<route>.creds.internal[/] or {creds_url}/<route>[/].
func baseURLRoute(base string) (string, bool) {
	base = strings.TrimSuffix(base, "/")
	if rest, ok := strings.CutPrefix(base, spec.CredsURLPlaceholder+"/"); ok && !strings.Contains(rest, "/") {
		return rest, true
	}
	host, isHTTP := strings.CutPrefix(base, "http://")
	route, isRoute := strings.CutSuffix(host, spec.CredsSuffix)
	return route, isHTTP && isRoute
}

// routeRe finds credential-route URLs in env values (any agent: Codex CLI's
// OPENAI_BASE_URL, Gemini CLI's GOOGLE_GEMINI_BASE_URL, ...).
var (
	routeRe     = regexp.MustCompile(`https?://([^/\s"'.:]+)` + regexp.QuoteMeta(spec.CredsSuffix))
	credsPathRe = regexp.MustCompile(regexp.QuoteMeta(spec.CredsURLPlaceholder) + `/([^/\s"'?#]*)`)
)

// routeProblems finds env values that name a credential route the namespace
// does not have, or reach one over https (the proxy only takes plain http
// for routes; it adds TLS itself).
func routeProblems(ns *spec.Namespace, a *spec.Agent) []string {
	var out []string
	keys := make([]string, 0, len(a.Env))
	for k := range a.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, m := range routeRe.FindAllStringSubmatch(a.Env[k], -1) {
			switch {
			case strings.HasPrefix(m[0], "https://"):
				out = append(out, fmt.Sprintf("%s uses %s; credential routes take http:// (the proxy adds TLS)", k, m[0]))
			case ns.Credential(m[1]) == nil:
				out = append(out, fmt.Sprintf("%s names route %q, which this namespace does not declare", k, m[1]))
			}
		}
		for _, m := range credsPathRe.FindAllStringSubmatch(a.Env[k], -1) {
			if ns.Credential(m[1]) == nil {
				out = append(out, fmt.Sprintf("%s names route %q, which this namespace does not declare", k, m[1]))
			}
		}
	}
	return out
}
