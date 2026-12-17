package ws_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumx-apps/go-office/internal/changes"
	"github.com/quantumx-apps/go-office/internal/ws"
)

// A writer whose transport disconnects releases its session from the lease
// but may still resume on a new transport within the idle window by proving
// its opaque session ID. The old transport stays fenced out.
func TestSingleWriterResumeAfterDisconnectWithinIdleWindow(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	delay := time.Hour
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", Saver: &recordingSaver{}, CacheDir: cache, SaveDelay: &delay})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	const key = "detach-resume-revision"

	alice := handshakeSID(t, h, key)
	auth := authWriter(t, h, key, alice, "alice", "edit", "")
	parts := resumeSession.FindStringSubmatch(auth)
	if len(parts) != 2 || parts[1] == "" {
		t.Fatalf("missing opaque coauthoring session ID: %s", auth)
	}
	resume := parts[1]

	postWriterPacket(h, key, alice, "1")

	newAlice := handshakeSID(t, h, key)
	resumed := authWriter(t, h, key, newAlice, "alice", "edit", resume)
	newParts := resumeSession.FindStringSubmatch(resumed)
	if len(newParts) != 2 || newParts[1] != resume {
		t.Fatalf("detached resume must keep its opaque coauthoring ID: %s", resumed)
	}
	if strings.Contains(resumed, `"type":"drop"`) {
		t.Fatalf("detached resume refused: %s", resumed)
	}

	postWriterPacket(h, key, alice, writePacket)
	mustDenyWriter(t, pollingGet(t, h, key, alice))

	postWriterPacket(h, key, newAlice, lockPacket)
	if out := pollingGet(t, h, key, newAlice); !strings.Contains(out, `"user":"alice1"`) {
		t.Fatalf("resumed author cannot lock: %s", out)
	}
	postWriterPacket(h, key, newAlice, writePacket)
	if count, err := changes.Count(filepath.Join(cache, key)); count != 1 || err != nil {
		t.Fatalf("resumed writer should append: %d (%v)", count, err)
	}
}
