package sandbox

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestStartVanishingSocket removes a host socket after it was listed, as any
// program may do, and expects a second try that still covers the other one.
func TestStartVanishingSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap not installed")
	}
	self, _ := os.Executable()
	dir, work := homeDir(t), homeDir(t)
	bin, stays, goes := filepath.Join(dir, "client"), filepath.Join(dir, "stays"), filepath.Join(dir, "goes")
	b, err := os.ReadFile(self) // where the sandbox can see it
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Fatal(err)
	}
	conns := serveUnix(t, stays)
	run := func(remove bool, script string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		tries := 0
		cmd, err := Start(func() (*exec.Cmd, error) {
			tries++
			out.Reset()
			var l net.Listener
			if tries == 1 && remove {
				var err error
				if l, err = net.Listen("unix", goes); err != nil {
					return nil, err
				}
			}
			cmd, err := Command(Spec{
				Command: []string{"sh", "-c", script}, Env: []string{"PATH=" + os.Getenv("PATH")},
				Writable: []string{work}, Workdir: work, Self: self,
			})
			if err != nil {
				return nil, err
			}
			if l != nil {
				if !strings.Contains(strings.Join(cmd.Args, " "), goes) {
					t.Error("the socket was not listed")
				}
				l.Close() // also removes the file
			}
			cmd.Stdout, cmd.Stderr = &out, &out
			return cmd, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		if strings.Contains(out.String(), "No permissions to create new namespace") {
			t.Skip("user namespaces not available: " + out.String())
		}
		return tries, out.String()
	}

	script := bin + " dial-unix " + stays + "; [ -e /proc/self/fd/3 ] && echo LEAK; echo done"
	// Other programs' sockets may vanish too, so there can be more tries.
	tries, out := run(true, script)
	if tries < 2 || !strings.Contains(out, "dial-unix failed") || !strings.HasSuffix(out, "done\n") {
		t.Errorf("%d tries: %s", tries, out)
	}
	if strings.Contains(out, "LEAK") {
		t.Error("the command got the pipe")
	}
	if n := conns(); n != 0 {
		t.Errorf("the other socket was reached %d times", n)
	}
	// A command that fails by itself is not run again.
	count := filepath.Join(work, "count")
	if _, out = run(false, "echo x >> "+count+"; exit 1"); out != "" {
		t.Errorf("output %q", out)
	}
	if b, _ := os.ReadFile(count); string(b) != "x\n" {
		t.Errorf("the command ran %d times", len(b)/2)
	}
}

func TestMasksChanged(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	args := []string{"bwrap", "--ro-bind", "/dev/null", f, "--", "x", "--ro-bind", "/dev/null", "/not/an/option"}
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := statMasks(args)
	if len(before) != 1 || masksChanged(before) {
		t.Errorf("unchanged file: %v", before)
	}
	// Replaced by another file of the same name.
	if err := os.WriteFile(f+"2", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f+"2", f); err != nil {
		t.Fatal(err)
	}
	if !masksChanged(before) {
		t.Error("a replaced file was not noticed")
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if !masksChanged(before) || !masksChanged(statMasks(args)) {
		t.Error("a removed file was not noticed")
	}
}
