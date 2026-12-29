package server

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pcbRecord builds the two records of one connection as macOS lists them.
func pcbRecord(laddr, faddr string, lport, fport, uid int) []byte {
	in := make([]byte, 104)
	binary.LittleEndian.PutUint32(in, 102) // padded to 104
	binary.LittleEndian.PutUint32(in[4:], xsoInpcb)
	binary.BigEndian.PutUint16(in[inpLport:], uint16(lport))
	binary.BigEndian.PutUint16(in[inpFport:], uint16(fport))
	copy(in[inpLaddr+12:], net.ParseIP(laddr).To4())
	copy(in[inpFaddr+12:], net.ParseIP(faddr).To4())
	so := make([]byte, 104)
	binary.LittleEndian.PutUint32(so, 104)
	binary.LittleEndian.PutUint32(so[4:], xsoSocket)
	binary.LittleEndian.PutUint32(so[soUID:], uint32(uid))
	other := make([]byte, 24)
	binary.LittleEndian.PutUint32(other, 24)
	binary.LittleEndian.PutUint32(other[4:], 0x020)
	return append(append(in, so...), other...)
}

func TestFindPeerUID(t *testing.T) {
	head := make([]byte, 24)
	binary.LittleEndian.PutUint32(head, 24)
	list := append([]byte{}, head...)
	list = append(list, pcbRecord("127.0.0.1", "127.0.0.1", 7000, 5000, 1)...) // nsctl's own end
	list = append(list, pcbRecord("10.0.0.1", "127.0.0.1", 5000, 7000, 2)...)
	list = append(list, pcbRecord("127.0.0.1", "127.0.0.1", 5000, 7001, 3)...)
	list = append(list, pcbRecord("127.0.0.1", "127.0.0.1", 5000, 7000, 501)...)
	list = append(list, head[:23]...)
	lo := net.ParseIP("127.0.0.1")
	remote, local := &net.TCPAddr{IP: lo, Port: 5000}, &net.TCPAddr{IP: lo, Port: 7000}
	if uid, err := findPeerUID(list, remote, local); err != nil || uid != 501 {
		t.Errorf("got %d, %v", uid, err)
	}
	if _, err := findPeerUID(list, &net.TCPAddr{IP: lo, Port: 5001}, local); err == nil {
		t.Error("a connection that is not listed got an owner")
	}
	// A list that is cut anywhere, or garbage, never panics or matches wrongly.
	for i := range list {
		if uid, err := findPeerUID(list[:i], remote, local); err == nil && uid != 501 {
			t.Fatalf("cut at %d: uid %d", i, uid)
		}
	}
	if _, err := findPeerUID(make([]byte, 100), remote, local); err == nil {
		t.Error("zeros got an owner")
	}
}

func TestPortsAreNotReused(t *testing.T) {
	var p portPicker
	seen := map[int]bool{}
	for i := 0; i < 200; i++ {
		l, port, err := p.listen()
		if err != nil {
			t.Fatal(err)
		}
		if seen[port] {
			t.Fatalf("port %d was handed out twice", port)
		}
		seen[port] = true
		l.Close()
	}
}

// An ownedListener refuses callers it cannot identify (here: every system
// but macOS), and closeAll ends open connections.
func TestOwnedListener(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	reasons := make(chan string, 10)
	ol := newOwnedListener(l, func(r string) { reasons <- r })
	defer ol.closeAll()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "in") })}
	go srv.Serve(ol)
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 1000)
	n, err := c.Read(buf)
	if runtime.GOOS != "darwin" {
		if n != 0 || err == nil {
			t.Fatalf("an unidentified caller was served: %q", buf[:n])
		}
		if r := <-reasons; !strings.Contains(r, "caller unknown") {
			t.Errorf("reason %q", r)
		}
		return
	}
	if !strings.HasSuffix(string(buf[:n]), "in") {
		t.Fatalf("own user refused: %q %v", buf[:n], err)
	}
	ol.closeAll()
	if _, err := io.ReadAll(c); err != nil && strings.Contains(err.Error(), "timeout") {
		t.Error("closeAll left the connection open")
	}
}

func TestKillDescendants(t *testing.T) {
	if _, err := os.Stat("/bin/ps"); err != nil {
		t.Skip("no /bin/ps")
	}
	// A child that is its own process group, so killing the parent's group
	// does not reach it.
	dir := t.TempDir()
	cmd := exec.Command("sh", "-c", `set -m; sleep 60 & echo $! > `+dir+`/pid; wait`)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	child := readPid(t, filepath.Join(dir, "pid"))
	defer syscall.Kill(child, syscall.SIGKILL)
	left := descendants(listProcs(), cmd.Process.Pid)
	if len(left) != 1 || left[0].pid != child {
		t.Fatalf("descendants %+v, want %d", left, child)
	}
	other := left[0]
	other.start = "another time"
	killProcs([]proc{other})
	if syscall.Kill(child, 0) != nil {
		t.Fatal("killed a process that only has the same pid")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	killProcs(left)
	waitGone(t, child)
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 200; i++ {
		b, _ := os.ReadFile(path)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && strings.HasSuffix(string(b), "\n") {
			return pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		// An orphan nobody reaps (a container without init) stays a zombie.
		out, _ := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if s := strings.TrimSpace(string(out)); s == "" || strings.HasPrefix(s, "Z") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("process %d is still running", pid)
}

// TestDarwinRun runs an agent under sandbox-exec through the server, on the
// macOS CI runner.
func TestDarwinRun(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "upstream-ok") }))
	defer up.Close()
	e := start(t, up)
	_, alice, _ := e.srv.Tokens().Create("alice", "")
	logs := func(id string) string {
		_, out := e.call(alice, "GET", "/v1/namespaces/a/runs/"+id+"/logs", "")
		return out
	}

	// The proxy (both forms of a route) and the MCP gateway answer the agent.
	run := e.run(alice, "sh", strings.Join([]string{
		`echo "cred=$(curl -s http://up.creds.internal/ok)"`,
		`echo "credpath=$(curl -s "$UP_BASE/ok")"`,
		`echo "mcp=$(curl -s -X POST -H 'content-type: application/json' "$NSCTL_MCP_URL/fake" -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}')"`,
	}, "; "))
	e.srv.runs.wait(run.ID)
	out := logs(run.ID)
	for _, want := range []string{"cred=upstream-ok", "credpath=upstream-ok", `"name":"fake-a"`} {
		if !strings.Contains(out, want) {
			ev, _ := e.srv.log.Read("a", 20)
			t.Fatalf("output lacks %q:\n%s\naudit: %+v", want, out, ev)
		}
	}

	// A child in its own session. It tries the proxy again after the run.
	child := func(name string) string {
		return `perl -MPOSIX -e 'POSIX::setsid(); open(F, ">` + name + `.pid"); print F "$$\n"; close(F);` +
			` while (1) { my $o = qx(curl -s --max-time 2 $ENV{UP_BASE}/ok); open(F, ">` + name + `.last"); print F $o || "refused"; close(F); select(undef, undef, undef, 0.1) }' &`
	}
	// Stopped: the child is found and killed.
	run = e.run(alice, "sh", child("stopped")+" wait")
	pid := readPid(t, filepath.Join(e.work, "stopped.pid"))
	defer syscall.Kill(pid, syscall.SIGKILL)
	if code, _ := e.call(alice, "POST", "/v1/namespaces/a/runs/"+run.ID+"/stop", ""); code != 200 {
		t.Fatalf("stop: %d", code)
	}
	waitGone(t, pid)

	// The agent ended by itself first: the child has no parent left to find it
	// by, but it has lost the proxy, and the run does not wait for it.
	begin := time.Now()
	run = e.run(alice, "sh", child("orphan")+` while ! grep -q upstream-ok orphan.last 2>/dev/null; do sleep 0.1; done; echo bye`)
	pid = readPid(t, filepath.Join(e.work, "orphan.pid"))
	defer syscall.Kill(pid, syscall.SIGKILL)
	e.srv.runs.wait(run.ID)
	if got := e.srv.runs.get("a", run.ID); got.State != StateExited || time.Since(begin) > 40*time.Second {
		t.Errorf("run %+v after %v", got, time.Since(begin))
	}
	if syscall.Kill(pid, 0) == nil {
		os.Remove(filepath.Join(e.work, "orphan.last"))
		waitFile(t, filepath.Join(e.work, "orphan.last"))
		if b, _ := os.ReadFile(filepath.Join(e.work, "orphan.last")); strings.Contains(string(b), "upstream-ok") {
			t.Error("a process left behind still reaches the proxy")
		}
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if st, err := os.Stat(path); err == nil && st.Size() > 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

// TestDarwinOtherUser connects to a namespace's proxy as another OS user.
func TestDarwinOtherUser(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "upstream-ok") }))
	defer up.Close()
	e := start(t, up)
	url := fmt.Sprintf("http://127.0.0.1:%d/creds/up/ok", e.srv.runtime("a").proxyPort)
	get := func(argv ...string) string {
		out, _ := exec.Command(argv[0], append(argv[1:], "curl", "-s", "--noproxy", "*", "--max-time", "5", url)...).Output()
		return string(out)
	}
	if got := get("env"); got != "upstream-ok" {
		t.Fatalf("own user: %q", got)
	}
	if err := exec.Command("sudo", "-n", "-u", "nobody", "true").Run(); err != nil {
		t.Skip("cannot become another user here")
	}
	if got := get("sudo", "-n", "-u", "nobody"); got != "" {
		t.Errorf("another user got %q", got)
	}
	ev, _ := e.srv.log.Read("a", 20)
	if last := ev[len(ev)-1]; last.Allowed || !strings.Contains(last.Reason, "another user") {
		t.Errorf("audit: %+v", last)
	}
}
