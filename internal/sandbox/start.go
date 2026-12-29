package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"time"
)

// maxStarts is how often Start tries, and readyWait how long it waits for one
// try to get through bwrap's setup.
const (
	maxStarts = 5
	readyWait = 10 * time.Second
)

// Cmd is a command and, if it is wrapped in bwrap, what Start needs to know.
type Cmd struct {
	*exec.Cmd

	initEnd int                    // where options of sandbox-init can be added; 0: not bwrap
	sockets map[string]os.FileInfo // the host sockets to cover, as listed
	denied  map[string]os.FileInfo // the DenyRead paths there are
}

// Start starts the command that build returns, and returns it running.
//
// On Linux, bwrap covers each host socket with a mount, and gives up if one of
// them is removed between the listing and the mount. Any program on the
// machine can do that at any time, so Start then builds the command again,
// with a new listing. build is called once for each try and must set up
// everything (output, pipes); in an earlier try only bwrap ran, never the
// command. No try leaves a socket uncovered to get through, and there is no
// other try if a DenyRead path changed: a new one would not cover it.
func Start(build func() (*Cmd, error)) (*exec.Cmd, error) {
	for try := 1; ; try++ {
		cmd, again, err := startOnce(build)
		if err != nil || !again || try == maxStarts {
			return cmd, err
		}
		_ = cmd.Wait() // every process of the sandbox has ended: the pipe is closed
	}
}

// startOnce is one try. again means that bwrap gave up because of a socket.
func startOnce(build func() (*Cmd, error)) (cmd *exec.Cmd, again bool, err error) {
	// Before build, which may open pipes that only cmd.Start closes.
	r, w, err := os.Pipe()
	if err != nil {
		return nil, false, err
	}
	defer r.Close()
	defer w.Close()
	c, err := build()
	if err != nil {
		return nil, false, err
	}
	if c.initEnd > 0 {
		c.ExtraFiles = append(c.ExtraFiles, w)
		c.Args = slices.Insert(c.Args, c.initEnd, "--ready-fd", fmt.Sprint(2+len(c.ExtraFiles)))
	}
	if err := c.Start(); err != nil {
		return nil, false, err
	}
	if c.initEnd == 0 { // there is no setup to wait for
		return c.Cmd, false, nil
	}
	w.Close()
	_ = r.SetReadDeadline(time.Now().Add(readyWait))
	n, err := r.Read(make([]byte, 1))
	// A slow setup is left to the caller, which can stop the command.
	failed := n == 0 && !errors.Is(err, os.ErrDeadlineExceeded)
	return c.Cmd, failed && changed(c.sockets, os.Lstat) && !changed(c.denied, os.Stat), nil
}

// statFunc is os.Lstat for sockets, and os.Stat for DenyRead paths: these may be
// links, and what they lead to is what gets hidden.
type statFunc func(string) (os.FileInfo, error)

// statAll returns the files as they are now (nil: gone).
func statAll(paths []string, stat statFunc) map[string]os.FileInfo {
	m := map[string]os.FileInfo{}
	for _, p := range paths {
		m[p], _ = stat(p)
	}
	return m
}

// changed reports whether one of the files is gone or another file now.
func changed(before map[string]os.FileInfo, stat statFunc) bool {
	for p, old := range before {
		now, err := stat(p)
		if old == nil || err != nil || !os.SameFile(old, now) {
			return true
		}
	}
	return false
}
