package server

import (
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/imohiyoko/agent/internal/audit"
)

// macOS has no process namespace, so a process that leaves the run's process
// group can outlive the run. Two things stop it (ADR 0012): each run has its
// own ports, the only ones its sandbox may connect to, and they are closed
// when the run ends; and the processes that can be found are killed.

// maxRetired is how many closed ports are remembered.
const maxRetired = 4096

// portPicker hands out loopback ports, never one that a run used before:
// what is left of that run could still connect to it.
type portPicker struct {
	mu   sync.Mutex
	used []int
}

func (p *portPicker) listen() (net.Listener, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var held []net.Listener // keep refused ports busy so the next try differs
	defer func() {
		for _, l := range held {
			l.Close()
		}
	}()
next:
	for i := 0; i < 100; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, 0, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		for _, u := range p.used {
			if u == port {
				held = append(held, l)
				continue next
			}
		}
		if p.used = append(p.used, port); len(p.used) > maxRetired {
			p.used = p.used[1:]
		}
		return l, port, nil
	}
	return nil, 0, errors.New("no unused loopback port")
}

// runPorts are one run's own proxy and MCP gateway ports. A nil *runPorts
// means the run uses the namespace's (Linux).
type runPorts struct {
	proxy, mcp int // 0 = none
	close      func()
}

func (s *Server) openRunPorts(rt *nsRuntime, withMCP bool) (*runPorts, error) {
	if s.goos != "darwin" {
		return nil, nil
	}
	rp := &runPorts{}
	var stops []func()
	rp.close = func() {
		for _, f := range stops {
			f()
		}
	}
	open := func(h http.Handler) (int, error) {
		l, port, err := s.ports.listen()
		if err != nil {
			return 0, err
		}
		ol := newOwnedListener(l, s.refused(rt.name()))
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
		go func() { _ = srv.Serve(ol) }()
		stops = append(stops, func() { _ = srv.Close(); ol.closeAll() })
		return port, nil
	}
	var err error
	if rp.proxy, err = open(rt.proxy); err == nil && withMCP {
		rp.mcp, err = open(rt.gateway)
	}
	if err != nil {
		rp.close()
		return nil, err
	}
	return rp, nil
}

// refused records a connection turned away by an ownedListener.
func (s *Server) refused(ns string) func(string) {
	return func(reason string) {
		s.log.Write(audit.Event{Namespace: ns, Kind: "connect", Action: "accept", Allowed: false, Reason: reason})
	}
}

// proc is one process; start tells it from a later one with the same pid.
type proc struct {
	pid, ppid int
	start     string
}

// listProcs returns every process, from ps.
func listProcs() []proc {
	cmd := exec.Command("/bin/ps", "-axo", "pid=,ppid=,lstart=") // sandbox-ok: nsctl's own fixed command
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var ps []proc
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			ps = append(ps, proc{pid, ppid, strings.Join(f[2:], " ")})
		}
	}
	return ps
}

// descendants returns the processes started, directly or not, by pid.
func descendants(all []proc, pid int) []proc {
	var out []proc
	seen := map[int]bool{pid: true}
	for grew := true; grew; {
		grew = false
		for _, p := range all {
			if seen[p.ppid] && !seen[p.pid] {
				seen[p.pid], grew = true, true
				out = append(out, p)
			}
		}
	}
	return out
}

// killProcs kills those of ps that are still the same process.
func killProcs(ps []proc) {
	if len(ps) == 0 {
		return
	}
	now := map[int]string{}
	for _, p := range listProcs() {
		now[p.pid] = p.start
	}
	for _, p := range ps {
		if p.pid > 1 && now[p.pid] == p.start {
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
}
