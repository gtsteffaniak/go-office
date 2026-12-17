package ws

import (
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"
)

func admitForTest(t *testing.T, h *Handler, sess *session, user, resumeID string) string {
	t.Helper()
	lease := h.leaseFor(sess.docKey)
	lease.mu.Lock()
	defer lease.mu.Unlock()
	req := &authRequest{User: authUser{ID: user}, Mode: "edit", SessionID: resumeID}
	return h.admitEditor(lease, sess, req, "http://test")
}

func disconnectForTest(t *testing.T, h *Handler, sess *session) {
	t.Helper()
	lease := h.leaseFor(sess.docKey)
	lease.mu.Lock()
	defer lease.mu.Unlock()
	h.disconnectEditor(lease, sess)
}

func writerCount(h *Handler) int {
	h.writersMu.Lock()
	defer h.writersMu.Unlock()
	return len(h.writers)
}

func TestWriterLeaseDetachReleasesSessionAndForgetDropsLease(t *testing.T) {
	ResetSessionsForTest()
	h := New("9.3.4", nil)
	t.Cleanup(h.Stop)
	const key = "cleanup-resume"

	sess := h.issueSession(key)
	sess.mu.Lock()
	sess.documentOpened = true
	sess.userID = "alice1"
	sess.mu.Unlock()
	if reason := admitForTest(t, h, sess, "alice", ""); reason != "" {
		t.Fatalf("admit alice: %s", reason)
	}
	lease := h.leaseFor(key)
	lease.mu.Lock()
	resumeID := lease.resumeID
	lease.mu.Unlock()
	if resumeID == "" {
		t.Fatal("admit did not issue a resume ID")
	}

	disconnectForTest(t, h, sess)
	lease.mu.Lock()
	owner, detached := lease.owner, lease.detached
	lease.mu.Unlock()
	if owner != nil {
		t.Fatal("detached lease still holds its session as owner")
	}
	if !detached {
		t.Fatal("lease not marked detached after disconnect")
	}
	if n := writerCount(h); n != 1 {
		t.Fatalf("detached lease dropped too early: writers=%d, want 1 for resume within the idle window", n)
	}

	// A resume on a new transport proves identity with the opaque resume ID
	// and inherits the detached session's resume state from the snapshot.
	resumed := h.issueSession(key)
	if reason := admitForTest(t, h, resumed, "alice", resumeID); reason != "" {
		t.Fatalf("resume after detach refused: %s", reason)
	}
	resumed.mu.Lock()
	opened, userID, sessResumeID := resumed.documentOpened, resumed.userID, resumed.sessionID
	resumed.mu.Unlock()
	if !opened || userID != "alice1" || sessResumeID != resumeID {
		t.Fatalf("resume snapshot not applied: opened=%v userID=%q sessionID=%q, want true/%q/%q",
			opened, userID, sessResumeID, "alice1", resumeID)
	}

	disconnectForTest(t, h, resumed)
	if !h.ForgetDocument(key) {
		t.Fatal("ForgetDocument kept a detached lease")
	}
	if n := writerCount(h); n != 0 {
		t.Fatalf("writers=%d after ForgetDocument, want 0", n)
	}

	// After the drop, the old resume ID is worthless and a fresh join must
	// omit it (the reload path), exactly as after a writer handoff.
	stale := h.issueSession(key)
	if reason := admitForTest(t, h, stale, "alice", resumeID); !strings.Contains(reason, "can no longer resume") {
		t.Fatalf("stale resume after ForgetDocument: reason=%q", reason)
	}
	fresh := h.issueSession(key)
	if reason := admitForTest(t, h, fresh, "alice", ""); reason != "" {
		t.Fatalf("fresh admit after ForgetDocument refused: %s", reason)
	}
}

func TestWriterLeaseForgetKeepsLiveWriterUntilIdle(t *testing.T) {
	ResetSessionsForTest()
	h := New("9.3.4", nil)
	t.Cleanup(h.Stop)
	const key = "cleanup-live"

	sess := h.issueSession(key)
	if reason := admitForTest(t, h, sess, "alice", ""); reason != "" {
		t.Fatalf("admit alice: %s", reason)
	}
	if h.ForgetDocument(key) {
		t.Fatal("ForgetDocument dropped a lease held by a live writer")
	}
	if n := writerCount(h); n != 1 {
		t.Fatalf("writers=%d after ForgetDocument on live writer, want 1", n)
	}

	lease := h.leaseFor(key)
	lease.mu.Lock()
	lease.lastSeen = time.Now().Add(-2 * h.writerTimeout())
	lease.mu.Unlock()
	if !h.ForgetDocument(key) {
		t.Fatal("ForgetDocument kept an idle-expired lease")
	}
	if n := writerCount(h); n != 0 {
		t.Fatalf("writers=%d after idle ForgetDocument, want 0", n)
	}
}

func TestClearDocumentSessionDropsLeases(t *testing.T) {
	ResetSessionsForTest()
	h := New("9.3.4", nil)
	t.Cleanup(h.Stop)

	const detachedKey = "cleanup-detached"
	sess := h.issueSession(detachedKey)
	if reason := admitForTest(t, h, sess, "alice", ""); reason != "" {
		t.Fatalf("admit alice: %s", reason)
	}
	disconnectForTest(t, h, sess)
	ClearDocumentSession(detachedKey)
	if n := writerCount(h); n != 0 {
		t.Fatalf("writers=%d after ClearDocumentSession of detached lease, want 0", n)
	}

	// Even a still-connected owner loses its lease when its sessions are
	// cleared, because the cleared session can never poll again.
	const liveKey = "cleanup-cleared-live"
	live := h.issueSession(liveKey)
	if reason := admitForTest(t, h, live, "bob", ""); reason != "" {
		t.Fatalf("admit bob: %s", reason)
	}
	ClearDocumentSession(liveKey)
	if n := writerCount(h); n != 0 {
		t.Fatalf("writers=%d after ClearDocumentSession of cleared live writer, want 0", n)
	}
}

func TestClearOwnedSessionsDropsLeases(t *testing.T) {
	ResetSessionsForTest()
	h := New("9.3.4", nil)
	t.Cleanup(h.Stop)

	for _, key := range []string{"cleanup-owned-a", "cleanup-owned-b"} {
		sess := h.issueSession(key)
		if reason := admitForTest(t, h, sess, "alice", ""); reason != "" {
			t.Fatalf("admit on %s: %s", key, reason)
		}
	}
	if n := writerCount(h); n != 2 {
		t.Fatalf("writers=%d before clear, want 2", n)
	}
	h.clearOwnedSessions()
	if n := writerCount(h); n != 0 {
		t.Fatalf("writers=%d after clearOwnedSessions, want 0", n)
	}
}

func TestDetachedLeaseDoesNotRetainSession(t *testing.T) {
	ResetSessionsForTest()
	h := New("9.3.4", nil)
	t.Cleanup(h.Stop)
	const key = "cleanup-gc"

	var ptr weak.Pointer[session]
	func() {
		sess := h.issueSession(key)
		ptr = weak.Make(sess)
		if reason := admitForTest(t, h, sess, "alice", ""); reason != "" {
			t.Fatalf("admit alice: %s", reason)
		}
		disconnectForTest(t, h, sess)
		ClearDocumentSession(key)
	}()
	for i := 0; i < 10 && ptr.Value() != nil; i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if ptr.Value() != nil {
		t.Fatal("session still reachable after detach and session clear")
	}
}
