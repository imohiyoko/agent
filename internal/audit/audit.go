// Package audit writes one JSON line per decision.
package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Event is one decision. Never put secret values in it.
type Event struct {
	Time      time.Time `json:"time"`
	Namespace string    `json:"namespace,omitempty"`
	Kind      string    `json:"kind"` // "egress", "credential", "mcp", "api", "run"
	Principal string    `json:"principal,omitempty"`
	Action    string    `json:"action,omitempty"`
	Target    string    `json:"target,omitempty"`
	Allowed   bool      `json:"allowed"`
	Reason    string    `json:"reason,omitempty"`
}

// Limits. Some fields carry values the agent chose (request targets, tool
// names), so Write cuts them; maxLine is far above what a cut event needs.
const (
	maxField = 4 << 10
	maxLine  = 1 << 20
	cutMark  = "...(truncated)"
)

func cut(s string) string {
	if len(s) <= maxField {
		return s
	}
	return strings.ToValidUTF8(s[:maxField], "") + cutMark
}

// Log appends events to <dir>/<namespace>.jsonl (or _api.jsonl when there is
// no namespace).
type Log struct {
	dir string
	mu  sync.Mutex
}

// New returns a log writing under dir.
func New(dir string) *Log { return &Log{dir: dir} }

// Write appends e. Errors are ignored on purpose: a full disk must not turn
// a deny into an allow, and callers decide before they log.
func (l *Log) Write(e Event) {
	if l == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	for _, f := range []*string{&e.Kind, &e.Principal, &e.Action, &e.Target, &e.Reason} {
		*f = cut(*f)
	}
	name := e.Namespace
	if name == "" {
		name = "_api"
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = os.MkdirAll(l.dir, 0o700)
	f, err := os.OpenFile(filepath.Join(l.dir, name+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// Read returns up to the last n events for a namespace. Lines that are too
// long or not valid events are skipped, so one bad line never hides the rest.
func (l *Log) Read(namespace string, n int) ([]Event, error) {
	f, err := os.Open(filepath.Join(l.dir, namespace+".jsonl"))
	if os.IsNotExist(err) {
		return []Event{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := []Event{}
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := readLine(r)
		var e Event
		if len(line) > 0 && json.Unmarshal(line, &e) == nil {
			if out = append(out, e); len(out) >= 2*n+1024 { // keep memory bounded
				out = append([]Event{}, out[len(out)-n:]...)
			}
		}
		if err != nil {
			if len(out) > n {
				out = out[len(out)-n:]
			}
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return out, err
		}
	}
}

// readLine returns the next line, or nil for a line longer than maxLine
// (which is read to its end without being kept).
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	long := false
	for {
		part, err := r.ReadSlice('\n')
		if long = long || len(line)+len(part) > maxLine; long {
			line = nil
		} else {
			line = append(line, part...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}
