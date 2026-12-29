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

// Start starts the command that build returns, and returns it running.
//
// On Linux, bwrap covers each host socket with a mount, and gives up if one of
// them is removed between the listing and the mount. Any program on the
// machine can do that at any time, so Start then builds the command again,
// with a new listing. build is called once for each try and must set up
// everything (output, pipes); in an earlier try only bwrap ran, never the
// command. No try leaves a socket uncovered to get through.
func Start(build func() (*exec.Cmd, error)) (*exec.Cmd, error) {
	for try := 1; ; try++ {
		cmd, err := build()
		if err != nil {
			return nil, err
		}
		i := initArgs(cmd.Args)
		if i < 0 { // not bwrap: there is no setup to wait for
			return cmd, cmd.Start()
		}
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.ExtraFiles = append(cmd.ExtraFiles, w)
		cmd.Args = slices.Insert(cmd.Args, i, "--ready-fd", fmt.Sprint(2+len(cmd.ExtraFiles)))
		before := statMasks(cmd.Args)
		err = cmd.Start()
		w.Close()
		if err != nil {
			r.Close()
			return nil, err
		}
		_ = r.SetReadDeadline(time.Now().Add(readyWait))
		n, err := r.Read(make([]byte, 1))
		r.Close()
		// A slow setup is left to the caller, which can stop the command. So
		// is a failure that another try would only repeat.
		if n == 1 || errors.Is(err, os.ErrDeadlineExceeded) || try == maxStarts || !masksChanged(before) {
			return cmd, nil
		}
		_ = cmd.Wait() // every process of the sandbox has ended: the pipe is closed
	}
}

// initArgs returns where the options of sandbox-init start in a command line
// made by LinuxArgs, or -1.
func initArgs(args []string) int {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--" {
			if args[i+1] == innerDir+"/nsctl" && args[i+2] == "sandbox-init" {
				return i + 3
			}
			return -1
		}
	}
	return -1
}

// statMasks returns the files that bwrap is told to cover, as they are now
// (nil: gone).
func statMasks(args []string) map[string]os.FileInfo {
	m := map[string]os.FileInfo{}
	for i := 0; i+2 < len(args) && args[i] != "--"; i++ {
		if args[i] == "--ro-bind" && args[i+1] == "/dev/null" {
			m[args[i+2]], _ = os.Lstat(args[i+2])
		}
	}
	return m
}

// masksChanged reports whether one of the files is gone or another file now.
func masksChanged(before map[string]os.FileInfo) bool {
	for p, old := range before {
		now, err := os.Lstat(p)
		if old == nil || err != nil || !os.SameFile(old, now) {
			return true
		}
	}
	return false
}
