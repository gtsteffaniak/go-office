package office_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumx-apps/go-office/internal/ws"

	office "github.com/quantumx-apps/go-office/pkg/office"
)

func TestCacheJanitorEvictsOldDirs(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "oldkey")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(old, oldTime, oldTime)

	j := office.NewCacheJanitorForTest(dir, time.Hour, 10, nil)
	j.SweepOnce()

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("expected old cache dir removed")
	}
}

func TestServerCloseStops(t *testing.T) {
	srv, err := office.New(nopStorage{}, office.Options{AssetDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv.Handler() // register coauthoring
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	_ = context.Background()
}

func TestCacheJanitorRetainsPendingUnreadableAndActive(t *testing.T) {
	root := t.TempDir()
	const active = "janitor-active"
	ws.SetActiveDocumentSessionForTest(active)
	t.Cleanup(ws.ResetSessionsForTest)
	old := time.Now().Add(-48 * time.Hour)
	for _, key := range []string{"pending", "corrupt", active, "clean"} {
		dir := filepath.Join(root, key)
		if err := os.MkdirAll(filepath.Join(dir, "changes"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for key, data := range map[string]string{"pending": `["edit"]`, "corrupt": "broken"} {
		if err := os.WriteFile(filepath.Join(root, key, "changes", "changes0.json"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var removed []string
	j := office.NewCacheJanitorForTest(root, time.Hour, 1, func(key string) {
		removed = append(removed, key)
	})
	j.SweepOnce()
	if len(removed) != 1 || removed[0] != "clean" {
		t.Fatalf("evicted cache keys = %v, want [clean]", removed)
	}
	for _, key := range []string{"pending", "corrupt", active} {
		if _, err := os.Stat(filepath.Join(root, key)); err != nil {
			t.Fatalf("protected cache %s was evicted: %v", key, err)
		}
	}
}
