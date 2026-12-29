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
	run := func(remove bool, script string, args ...string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		tries := 0
		cmd, err := Start(func() (*Cmd, error) {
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
				Command: append([]string{"sh", "-c", script, "sh"}, args...), Env: []string{"PATH=" + os.Getenv("PATH")},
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

	script := `"$1" dial-unix "$2"; [ -e /proc/self/fd/3 ] && echo LEAK; echo done`
	// Other programs' sockets may vanish too, so there can be more tries.
	tries, out := run(true, script, bin, stays)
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
	if _, out = run(false, `echo x >> "$1"; exit 1`, count); out != "" {
		t.Errorf("output %q", out)
	}
	if b, _ := os.ReadFile(count); string(b) != "x\n" {
		t.Errorf("the command ran %d times", len(b)/2)
	}
}

// If a DenyRead file went away, there is no other try that does not hide it,
// also if it was behind a link that stays: it could come back.
func TestStartDenyReadGone(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil || runtime.GOOS != "linux" {
		t.Skip("linux with bwrap only")
	}
	self, _ := os.Executable()
	for _, tc := range []struct {
		name, deny string
		try        int // the build in which the file goes away
	}{{"before bwrap", "key", 1}, {"behind a link", "link", 1}, {"before the next try", "key", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := homeDir(t)
			key, sock := filepath.Join(dir, "key"), filepath.Join(dir, "sock")
			if err := os.WriteFile(key, []byte("secret-a"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(key, filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			l, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			tries := 0
			var out bytes.Buffer
			cmd, err := Start(func() (*Cmd, error) {
				tries++
				if tries == 2 && tc.try == 2 {
					os.Remove(key)
				}
				cmd, err := Command(Spec{Command: []string{"echo", "ran"}, DenyRead: []string{filepath.Join(dir, tc.deny)}, Workdir: "/tmp", Self: self})
				l.Close()
				if tc.try == 1 {
					os.Remove(key)
				}
				if cmd != nil {
					cmd.Stdout = &out
				}
				return cmd, err
			})
			if err == nil {
				_ = cmd.Wait()
			}
			if err == nil || !strings.Contains(err.Error(), "went away") || tries != 2 || out.Len() != 0 {
				t.Errorf("%d tries, %v, output %q", tries, err, out.String())
			}
		})
	}
}

func TestChanged(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	write := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !changed(statAll([]string{f})) {
		t.Error("a file that was gone right after it was listed")
	}
	write(f)
	before := statAll([]string{f})
	if changed(before) {
		t.Error("the same file")
	}
	write(f + "2")
	if err := os.Rename(f+"2", f); err != nil {
		t.Fatal(err)
	}
	if !changed(before) {
		t.Error("a replaced file was not noticed")
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if !changed(before) {
		t.Error("a removed file was not noticed")
	}
}
