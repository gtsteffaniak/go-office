package ws

import (
	"crypto/subtle"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quantumx-apps/go-office/internal/changes"
)

const defaultWriterIdleTimeout = 90 * time.Second

// writerLease is scoped to a Handler and document revision key. Its lock
// covers both admission and synchronous dispatch (including journal append).
// In-flight conversion is tracked separately by the save scheduler.
type writerLease struct {
	mu       sync.Mutex
	owner    *session
	user     string
	resumeID string
	lastSeen time.Time
	origin   string
	detached bool
}

func (h *Handler) leaseFor(key string) *writerLease {
	h.writersMu.Lock()
	defer h.writersMu.Unlock()
	if h.writers == nil {
		h.writers = make(map[string]*writerLease)
	}
	if existing := h.writers[key]; existing != nil {
		return existing
	}
	lease := &writerLease{}
	h.writers[key] = lease
	return lease
}

func (h *Handler) expireWriter(lease *writerLease, now time.Time) {
	if lease.owner != nil && !lease.detached && now.Sub(lease.lastSeen) >= h.writerIdleTimeout {
		h.detachWriter(lease)
	}
}

func (h *Handler) detachWriter(lease *writerLease) {
	if lease.owner != nil && !lease.detached {
		lease.detached = true
		lease.owner.setWriter(false)
		lease.owner.noteDisconnect()
		lease.owner.cancelOpen()
	}
}

func (h *Handler) touchWriter(lease *writerLease, sess *session, now time.Time) {
	h.expireWriter(lease, now)
	if lease.owner == sess && !lease.detached {
		lease.lastSeen = now
	}
}

func (h *Handler) pendingEdits(key string) (int, error) {
	if h.cacheDir == "" {
		return 0, nil
	}
	return changes.Count(filepath.Join(h.cacheDir, key))
}

// admitEditor runs with the revision lock held. An existing writer can
// reconnect with its server-issued transport or by proving both the identity
// and its opaque editor session ID. Neither a matching username alone nor a
// freshly requested config is proof of ownership.
func (h *Handler) admitEditor(lease *writerLease, sess *session, req *authRequest, origin string) string {
	now := time.Now()
	h.expireWriter(lease, now)
	if sess.isFenced() {
		return "This editor session was replaced. Reload the document."
	}
	if !h.matchesRegisteredSource(sess.docKey, *req) {
		return "The source does not match this document revision."
	}
	view := req.IsCloseCoauthoring || strings.EqualFold(strings.TrimSpace(req.Mode), "view")
	if !view && sess.wasViewer() {
		return "A viewing session must reopen before it can edit."
	}
	user := authIdentity(req.User.ID)
	if lease.owner == sess {
		if lease.detached && sess.openInProgress() {
			return "The previous editor is still opening. Retry shortly."
		}
		if view || user != lease.user || (req.SessionID != "" && req.SessionID != lease.resumeID) {
			return "This request does not match the active writer."
		}
		lease.lastSeen, lease.detached = now, false
		sess.setWriter(true)
		return ""
	}
	if !view && lease.owner != nil && user == lease.user &&
		req.SessionID != "" && subtle.ConstantTimeCompare([]byte(req.SessionID), []byte(lease.resumeID)) == 1 {
		if lease.owner.openInProgress() {
			return "The previous editor is still opening. Retry shortly."
		}
		// Fence the previous transport. The pinned SDK retains the first
		// editor session ID on reconnect; keep it for this logical editor only.
		old := lease.owner
		sess.resumeEditor(old, lease.resumeID)
		old.fence()
		lease.owner = sess
		lease.lastSeen, lease.detached = now, false
		sess.setWriter(true)
		return ""
	}
	if !view && req.SessionID != "" {
		return "This editor session can no longer resume. Reload the document."
	}
	if lease.owner != nil && !lease.detached {
		return "This document already has an active editor. Close it and retry."
	}
	if h.Scheduler != nil && h.Scheduler.hasUnsettledFlush(sess.docKey) {
		return "The previous editor is still saving. Retry shortly."
	}
	pending, err := h.pendingEdits(sess.docKey)
	if err != nil {
		return "The edit journal needs recovery before this document can open."
	}
	if pending > 0 {
		if lease.owner != nil && h.Scheduler != nil {
			// Retry using the previous writer's registered routing, not the
			// joining client's metadata. The join still fails for this attempt.
			h.Scheduler.scheduleImmediate(sess.docKey, lease.origin, false)
		}
		return "The previous editor has unsaved changes. Retry after recovery."
	}

	otherOpen := false
	forEachSession(sess.docKey, func(other *session) {
		if other != sess && other.belongsTo(h) && other.openInProgress() {
			otherOpen = true
		}
	})
	if otherOpen {
		return "An editor is still opening this document. Retry shortly."
	}
	if view {
		// A viewer may open a clean revision but can never update the metadata
		// used by outbound callbacks or obtain a lock or append a change.
		sess.setViewer()
		return ""
	}
	if lease.owner != nil {
		lease.owner.fence()
	}
	if h.Scheduler != nil {
		h.Scheduler.resetWriterIntent(sess.docKey)
	}
	lease.owner, lease.user = sess, user
	lease.resumeID, lease.origin = sess.ensureEditorSessionID(), origin
	lease.lastSeen, lease.detached = now, false
	sess.setWriter(true)
	h.registerDocumentSession(sess.docKey, *req)
	return ""
}

// disconnectEditor runs under the revision lock for both the SDK's
// Socket.IO close message and Engine.IO transport teardown.
func (h *Handler) disconnectEditor(lease *writerLease, sess *session) {
	if lease.owner != sess {
		sess.noteDisconnect()
		sess.cancelOpen()
		return
	}
	h.detachWriter(lease)
	if n, err := h.pendingEdits(sess.docKey); err == nil && n > 0 &&
		h.Scheduler != nil && !h.Scheduler.hasUnsettledFlush(sess.docKey) {
		h.Scheduler.scheduleImmediate(sess.docKey, lease.origin, false)
	}
}

func authIdentity(user string) string {
	if user == "" {
		return "user"
	}
	return user
}

func (h *Handler) dispatchEditorMessage(lease *writerLease, sess *session, msg map[string]any, r *http.Request) {
	switch messageType(msg) {
	case "isSaveLock", "getLock", "saveChanges", "forceSaveStart":
		if lease.owner != sess || lease.detached || sess.isFenced() {
			sess.enqueue(closeWithReason(closeCodeAccessDeny, "This session does not own the document's writer lease."))
			return
		}
	}
	h.handleSaveMessage(sess, msg, sess.docKey, r)
}
