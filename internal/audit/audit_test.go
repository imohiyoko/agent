package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLongFieldsAreCut(t *testing.T) {
	l := New(t.TempDir())
	l.Write(Event{Namespace: "a", Kind: "egress", Target: strings.Repeat("あ", 1<<20), Reason: strings.Repeat("\x01", 1<<20)})
	l.Write(Event{Namespace: "a", Kind: "egress", Target: "next"})
	ev, err := l.Read("a", 10)
	if err != nil || len(ev) != 2 {
		t.Fatalf("got %d events, %v", len(ev), err)
	}
	if got := ev[0].Target; len(got) > maxField+len(cutMark) || !strings.HasSuffix(got, cutMark) || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("target not cut cleanly: %d bytes", len(got))
	}
	if ev[1].Target != "next" {
		t.Errorf("got %+v", ev[1])
	}
}

// Logs written before fields were cut may hold a line of any length.
func TestReadSkipsBadLines(t *testing.T) {
	dir := t.TempDir()
	log := `{"kind":"one"}` + "\n" +
		`{"kind":"` + strings.Repeat("x", maxLine) + `"}` + "\n" +
		"not json\n\n" +
		`{"kind":"two"}` + "\n" + `{"kind":"three"}` // no newline at the end
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := New(dir).Read("a", 2)
	if err != nil || len(ev) != 2 || ev[0].Kind != "two" || ev[1].Kind != "three" {
		t.Fatalf("got %+v, %v", ev, err)
	}
}

func TestReadKeepsTheLast(t *testing.T) {
	dir := t.TempDir()
	log := strings.Repeat(`{"kind":"old"}`+"\n", 5000) + `{"kind":"new"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "a.jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := New(dir).Read("a", 3)
	if err != nil || len(ev) != 3 || ev[2].Kind != "new" || ev[0].Kind != "old" {
		t.Fatalf("got %+v, %v", ev, err)
	}
}
