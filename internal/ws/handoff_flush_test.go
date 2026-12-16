package ws

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type handoffSaver func(context.Context, string, string, bool) error

func (f handoffSaver) FlushDocument(ctx context.Context, key, origin string, force bool) error {
	return f(ctx, key, origin, force)
}

func TestHandoffCannotPassDebouncedOrRunningFlush(t *testing.T) {
	delay := 25 * time.Millisecond
	started, finish := make(chan struct{}), make(chan struct{})
	s := newSaveScheduler(t.TempDir(), handoffSaver(func(context.Context, string, string, bool) error {
		close(started)
		<-finish
		return nil
	}), nil, &delay, nil)
	s.schedule("doc", "", false)
	if !s.hasUnsettledFlush("doc") {
		t.Fatal("debounced work was invisible to handoff")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("flush did not start")
	}
	if !s.hasUnsettledFlush("doc") {
		t.Error("in-flight work was invisible to handoff")
	}
	close(finish)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.drain(ctx); err != nil || s.hasUnsettledFlush("doc") {
		t.Fatalf("flush did not settle: %v", err)
	}
}

func TestHandoffFailedConversionKeepsJournal(t *testing.T) {
	d := t.TempDir()
	const key = "doc"
	cache := filepath.Join(d, key)
	if _, err := appendChanges(cache, []string{"edit"}); err != nil {
		t.Fatal(err)
	}
	s := newSaveScheduler(d, handoffSaver(func(context.Context, string, string, bool) error {
		return errors.New("convert: x2t: exit status 80")
	}), nil, nil, nil)
	if err := s.runOneFlush(key, "", true); err == nil {
		t.Fatal("expected conversion error")
	}
	if n, err := maxChangeIndex(cache); err != nil || n != 1 {
		t.Fatalf("recovery edit lost: %d %v", n, err)
	}
}

func TestHandoffCorruptJournalBlocksOpening(t *testing.T) {
	cacheDir := t.TempDir()
	const key = "revision"
	changesDir := filepath.Join(cacheDir, key, "changes")
	if err := os.MkdirAll(changesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(changesDir, "changes0.json")
	const corrupt = "incomplete edit journal"
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	opener := &Opener{CacheDir: cacheDir}
	packets, err := opener.Open(context.Background(), "", "", key, openCmd{
		Command: "open", URL: "http://unused.invalid/document.docx", Format: "docx",
	})
	if err != nil || len(packets) != 1 || !strings.Contains(packets[0], "cannot read pending document edits") {
		t.Fatalf("expected a recovery error, got %v, %v", packets, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != corrupt {
		t.Fatalf("corrupt journal changed: %q, %v", raw, err)
	}
}
