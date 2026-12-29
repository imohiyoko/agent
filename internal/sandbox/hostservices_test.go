package sandbox

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseUnixSockets(t *testing.T) {
	in := `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 20 /run/docker.sock
0000000000000000: 00000003 00000000 00000000 0001 03    18
0000000000000000: 00000002 00000000 00010000 0001 01 3320 /home/u/with space/a.sock
0000000000000000: 00000003 00000000 00000000 0001 03 3321 /run/docker.sock
0000000000000000: 00000002 00000000 00010000 0001 01 21 @abstract
0000000000000000: 00000002 00000000 00010000 0001 01 22 relative.sock
`
	got, err := parseUnixSockets(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/home/u/with space/a.sock", "/run/docker.sock"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHideHostSockets(t *testing.T) {
	work := t.TempDir()
	real, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Join(hideHostSockets([]string{"/opt/x/a.sock", real + "/own.sock", "/opt/workother/b.sock"}, []string{work, "/opt/work"}, nil, nil), " ")
	for _, want := range []string{"--ro-bind /dev/null /opt/x/a.sock", "--ro-bind /dev/null /opt/workother/b.sock"} {
		if !strings.Contains(s, want) {
			t.Errorf("args lack %q: %s", want, s)
		}
	}
	if strings.Contains(s, "own.sock") {
		t.Errorf("a socket under a writable path was hidden: %s", s)
	}
}

// homeDir makes a directory in HOME: outside /tmp, which the Linux sandbox
// replaces.
func homeDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	d, err := os.MkdirTemp(home, ".nsctl-t-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// serveUnix listens on path and counts connections.
func serveUnix(t *testing.T, path string) (conns func() int) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	ch := make(chan struct{}, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			ch <- struct{}{}
			c.Close()
		}
	}()
	return func() int { time.Sleep(100 * time.Millisecond); return len(ch) }
}

// TestHostUnixSockets checks, in a real sandbox, that a host socket cannot be
// reached. The test binary is the client (see TestMain).
func TestHostUnixSockets(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil && runtime.GOOS == "linux" {
		t.Skip("bwrap not installed")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The binary itself must be visible inside, so not in /tmp.
	bin := filepath.Join(homeDir(t), "client")
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Fatal(err)
	}
	work := homeDir(t)
	socks := []string{filepath.Join(homeDir(t), "s")}
	if runtime.GOOS == "linux" {
		if d, err := os.MkdirTemp("/run", "nsctl-t-"); err == nil {
			t.Cleanup(func() { os.RemoveAll(d) })
			socks = append(socks, filepath.Join(d, "s"))
		} else {
			t.Logf("/run is not writable; testing only a socket in HOME")
		}
	}
	for _, sock := range socks {
		conns := serveUnix(t, sock)
		// Without the sandbox the client gets through.
		if out, err := exec.Command(bin, "dial-unix", sock).CombinedOutput(); err != nil || conns() != 1 {
			t.Fatalf("control: %v %s", err, out)
		}
		cmd, err := Command(Spec{
			Command: []string{bin, "dial-unix", sock}, Env: []string{"PATH=" + os.Getenv("PATH")},
			Writable: []string{work}, Workdir: work, Self: self,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "No permissions to create new namespace") {
			t.Skip("user namespaces not available: " + string(out))
		}
		if err == nil || !strings.Contains(string(out), "dial-unix failed") || conns() != 1 {
			t.Errorf("%s: reached from the sandbox, or the client did not run: %v %s", sock, err, out)
		}
	}
}

// TestDarwinHostServices checks that programs outside the sandbox cannot be
// used from inside, and that ordinary tools still work. Each denied command is
// first run without the sandbox, so a check cannot pass because the command
// does not work at all.
func TestDarwinHostServices(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	work, outside := homeDir(t), homeDir(t)
	home, _ := os.UserHomeDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=/tmp"}
	run := func(sandboxed bool, script string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env, cmd.Dir = env, work
		if sandboxed {
			var err error
			cmd, err = Command(Spec{Command: []string{"sh", "-c", script}, Env: env, Writable: []string{work}, Workdir: work, ProxyPort: 1})
			if err != nil {
				t.Fatal(err)
			}
		}
		timer := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	for name, script := range map[string]string{
		"shell":    `id -un && date && ls / >/dev/null && echo x > f && cat f | wc -l && mktemp && sleep 0.1 & wait $!`,
		"signal":   `sleep 30 & kill $!`,
		"git":      `git init -q r && cd r && git -c user.name=a -c user.email=a@example.com commit -q --allow-empty -m x && git log --oneline`,
		"python":   `python3 -c 'import subprocess,urllib.request,getpass; getpass.getuser(); urllib.request.getproxies(); print(subprocess.check_output(["echo","ok"]))'`,
		"node":     `node -e 'const fs=require("fs");const w=fs.watch(".",{recursive:true},()=>{w.close();console.log("seen")});setTimeout(()=>fs.writeFileSync("n","1"),500);setTimeout(()=>process.exit(3),8000).unref()'`,
		"loopback": `python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); s.listen()'`,
	} {
		if out, err := run(false, script); err != nil {
			if os.Getenv("CI") != "" {
				t.Errorf("control: %s does not work outside the sandbox: %v %s", name, err, out)
			}
			t.Logf("%s: does not work outside either, skipped: %v %s", name, err, out)
			continue
		}
		if out, err := run(true, script); err != nil {
			t.Errorf("%s does not work in the sandbox: %v %s", name, err, out)
		}
	}

	// launchd must not start a program for the agent.
	label := "nsctl-test-" + filepath.Base(outside)
	t.Cleanup(func() { _ = exec.Command("launchctl", "remove", label).Run() })
	submit := `launchctl submit -l ` + label + ` -- /usr/bin/touch `
	appears := func(p string) bool {
		for i := 0; i < 30; i++ {
			if _, err := os.Stat(p); err == nil {
				return true
			}
			time.Sleep(100 * time.Millisecond)
		}
		return false
	}
	out, err := run(false, submit+outside+"/control")
	if !appears(outside + "/control") {
		t.Errorf("control: launchctl submit does nothing here: %v %s", err, out)
	}
	_ = exec.Command("launchctl", "remove", label).Run() // launchd keeps restarting it
	if out, _ := run(true, submit+outside+"/escaped"); appears(outside + "/escaped") {
		t.Errorf("launchd ran a program for the sandbox: %s", out)
	}

	// Nor may the clipboard or the Keychain be read.
	kc := filepath.Join(outside, "t.keychain-db")
	if out, err := run(false, `security create-keychain -p pw `+kc+` && security unlock-keychain -p pw `+kc+
		` && security add-generic-password -a a -s nsctl-test -w hidden-value -A `+kc+` && printf hidden-value | pbcopy`); err != nil {
		t.Fatalf("control: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("security", "delete-keychain", kc).Run() })
	for name, script := range map[string]string{
		"keychain":  `security find-generic-password -s nsctl-test -w ` + kc,
		"clipboard": `pbpaste`,
	} {
		if out, err := run(false, script); !strings.Contains(out, "hidden-value") {
			t.Errorf("control: %s: %v %s", name, err, out)
		}
		if out, _ := run(true, script); strings.Contains(out, "hidden-value") {
			t.Errorf("%s was read from the sandbox", name)
		}
	}
}
