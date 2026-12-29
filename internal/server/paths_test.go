package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/agent/internal/spec"
)

func mkdirs(t *testing.T, ds ...string) {
	t.Helper()
	for _, d := range ds {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckWritable(t *testing.T) {
	root := t.TempDir()
	j := func(p string) string { return filepath.Join(root, p) }
	mkdirs(t, j("conf/namespaces"), j("state"), j("secrets"), j("work/sub"), j("dotfiles"))
	os.WriteFile(j("dotfiles/a.yaml"), nil, 0o600)
	os.Symlink(j("dotfiles/a.yaml"), j("conf/namespaces/a.yaml"))
	os.Symlink(j("conf"), j("work/link"))
	c := &Config{Path: j("conf/nsctl.yaml"), NamespacesDir: j("conf/namespaces"), StateDir: j("state"), SecretsFile: j("secrets/secrets.yaml"), Home: "/nonexistent-home"}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	check := func(w string) error {
		ns := &spec.Namespace{Name: "a", File: j("conf/namespaces/a.yaml"), Filesystem: spec.Filesystem{Writable: []string{w}}}
		return CheckWritable(c, &spec.Set{Namespaces: map[string]*spec.Namespace{"a": ns}})
	}
	for w, want := range map[string]string{
		root:                      "overlaps",
		j("conf"):                 "overlaps the declarations",
		j("conf/namespaces"):      "overlaps the declarations",
		j("conf/namespaces/deep"): "overlaps the declarations",
		j("conf/nsctl.yaml"):      "overlaps the config file",
		j("dotfiles"):             "overlaps the declarations",
		j("state/public"):         "overlaps the state directory",
		j("secrets"):              "overlaps the secrets file",
		filepath.Dir(self):        "overlaps the nsctl program",
		j("work/link"):            "overlaps",
		"/etc":                    "too broad",
	} {
		if err := check(w); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", w, want, err)
		}
	}
	for _, w := range []string{j("work"), j("work/sub"), j("conf2"), j("statement")} {
		if err := check(w); err != nil {
			t.Errorf("%s: %v", w, err)
		}
	}
}

func TestHiddenSecretsDir(t *testing.T) {
	home := t.TempDir()
	j := func(p string) string { return filepath.Join(home, p) }
	mkdirs(t, j(".config/nsctl"), j("mixed/work"), j("elsewhere"))
	ns := &spec.Namespace{Name: "a", Filesystem: spec.Filesystem{Writable: []string{j("mixed/work")}}}
	hidden := func(file string) string {
		c := &Config{StateDir: j("state"), SecretsFile: j(file), Home: home}
		return strings.TrimPrefix(strings.Join(c.hidden(ns, &spec.Set{}), " "), j("state/private")+" ")
	}
	for file, want := range map[string]string{
		".config/nsctl/secrets.yaml": j(".config/nsctl"),
		".config/secrets.yaml":       j(".config/secrets.yaml"), // other programs' settings are there
		"secrets.yaml":               j("secrets.yaml"),
		"mixed/secrets.yaml":         j("mixed/secrets.yaml"), // holds a writable path
	} {
		if got := hidden(file); got != want {
			t.Errorf("%s: hidden %q, want %q", file, got, want)
		}
	}
	os.WriteFile(j("elsewhere/s.yaml"), nil, 0o600)
	os.Symlink(j("elsewhere/s.yaml"), j(".config/nsctl/secrets.yaml"))
	if got := hidden(".config/nsctl/secrets.yaml"); !strings.HasSuffix(got, "/elsewhere/s.yaml") {
		t.Errorf("the file the link leads to is not hidden: %q", got)
	}
}

// TestSecretsStayHiddenWhenReplaced replaces the secrets file while an agent
// runs, the way nsctl secret set does.
func TestSecretsStayHiddenWhenReplaced(t *testing.T) {
	needSandbox(t)
	up := httptest.NewTLSServer(http.NotFoundHandler())
	defer up.Close()
	e := start(t, up)
	dir := filepath.Join(filepath.Dir(e.work), "conf")
	mkdirs(t, dir)
	e.cfg.SecretsFile = filepath.Join(dir, "secrets.yaml")
	_, alice, _ := e.srv.Tokens().Create("alice", "")
	// Both cases of the finding: replaced (old exists) and created later.
	os.WriteFile(filepath.Join(dir, "old.yaml"), []byte("old-value"), 0o600)
	run := e.run(alice, "sh", `touch ready; while [ ! -e go ]; do sleep 0.05; done; cat `+dir+`/* 2>&1; echo end`)
	waitFor(t, filepath.Join(e.work, "ready"))
	for _, f := range []string{"old.yaml", "secrets.yaml"} {
		os.WriteFile(filepath.Join(dir, "tmp"), []byte("new-value"), 0o600)
		if err := os.Rename(filepath.Join(dir, "tmp"), filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(e.work, "go"), nil, 0o600)
	e.srv.runs.wait(run.ID)
	_, out := e.call(alice, "GET", "/v1/namespaces/a/runs/"+run.ID+"/logs", "")
	if !strings.Contains(out, "end") || strings.Contains(out, "-value") {
		t.Errorf("output: %s", out)
	}
}

// TestWritableSwappedForLink: an agent replaces a directory it may write with
// a link to the declarations; the next start is refused.
func TestWritableSwappedForLink(t *testing.T) {
	needSandbox(t)
	up := httptest.NewTLSServer(http.NotFoundHandler())
	defer up.Close()
	e := start(t, up)
	sub := filepath.Join(e.work, "sub")
	mkdirs(t, sub)
	ns := e.srv.nsSet().Namespaces["a"]
	ns.Filesystem.Writable = append(ns.Filesystem.Writable, sub)
	run, err := e.srv.runs.start(ns, "second", "alice", launch{})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.runs.wait(run.ID) // stopping a run that has just begun can take 10 s
	os.Remove(sub)
	os.Symlink(e.nsDir, sub)
	if _, err := e.srv.runs.start(ns, "second", "alice", launch{}); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("started with the declarations writable: %v", err)
	}
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

func TestCommandVisible(t *testing.T) {
	home := t.TempDir()
	j := func(p string) string { return filepath.Join(home, p) }
	mkdirs(t, j("bin"), j("share"), j("work"))
	os.WriteFile(j("share/tool"), []byte("#!/bin/sh\n"), 0o700)
	os.Symlink(j("share/tool"), j("bin/tool"))
	c := &Config{Home: home}
	try := func(cmd string, readable ...string) error {
		return c.commandVisible(&spec.Namespace{Filesystem: spec.Filesystem{Readable: readable, Writable: []string{j("work")}}}, cmd)
	}
	for _, rs := range [][]string{nil, {j("bin")}, {j("share")}} {
		if err := try(j("bin/tool"), rs...); err == nil || !strings.Contains(err.Error(), "filesystem.readable") {
			t.Errorf("readable %v: %v", rs, err)
		}
	}
	for _, rs := range [][]string{{j("bin"), j("share")}, {home}} {
		if err := try(j("bin/tool"), rs...); err != nil {
			t.Errorf("readable %v: %v", rs, err)
		}
	}
	if err := try("sh"); err != nil {
		t.Errorf("a system command: %v", err)
	}
}

func TestOtherNamespacesWorkIsHidden(t *testing.T) {
	c := &Config{StateDir: "/s", SecretsFile: "/x/secrets.yaml", Home: "/nonexistent-home"}
	ns := func(n string, w ...string) *spec.Namespace {
		return &spec.Namespace{Name: n, Filesystem: spec.Filesystem{Writable: w}}
	}
	a := ns("a", "/srv/a", "/srv/shared")
	got := strings.Join(c.hidden(a, &spec.Set{Namespaces: map[string]*spec.Namespace{"a": a, "b": ns("b", "/srv/b", "/srv/shared/b")}}), " ")
	if !strings.Contains(got, "/srv/b") || strings.Contains(got, "/srv/shared") || strings.Contains(got, "/srv/a") {
		t.Errorf("hidden: %s", got)
	}
}
