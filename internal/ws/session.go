package ws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

const defaultSessionID = "go-office"

type session struct {
	docKey   string
	eioSID   string
	build    BuildInfo
	basePath string
	handler  *Handler // immutable for an issued polling transport

	mu sync.Mutex

	outbox  []string
	waitCh  chan struct{}
	waitGen uint64

	namespaceAck   bool
	infoSent       bool
	authSent       bool
	openStarted    bool
	documentOpened bool
	openGen        uint64
	openCancel     context.CancelFunc
	openActive     int
	writer         bool
	viewer         bool
	closed         bool
	fenced         bool

	sessionID string
	indexUser int
	userID    string // participant id: original user id + indexUser (sdkjs _userId)

	configEpochAtCreate uint64
}

var coauthoringSessions = sessionRegistry{sessions: make(map[string]*session)}

type sessionRegistry struct {
	mu       sync.RWMutex
	sessions map[string]*session
}

func sessionKey(sid, docKey string) string {
	if sid == "" {
		sid = defaultSessionID
	}
	return sid + "\x00" + docKey
}

func getSession(sid, docKey string, build BuildInfo, basePath string) *session {
	return coauthoringSessions.get(sid, docKey, build, basePath)
}

func (r *sessionRegistry) get(sid, docKey string, build BuildInfo, basePath string) *session {
	key := sessionKey(sid, docKey)

	r.mu.RLock()
	s, ok := r.sessions[key]
	r.mu.RUnlock()
	if ok {
		s.applyBuildBase(build, basePath)
		s.setEioSID(sid)
		return s
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok = r.sessions[key]; ok {
		s.applyBuildBase(build, basePath)
		s.setEioSID(sid)
		return s
	}
	s = &session{
		docKey:              docKey,
		eioSID:              sid,
		build:               build,
		basePath:            basePath,
		indexUser:           1,
		configEpochAtCreate: documentConfigEpoch(docKey),
	}
	r.sessions[key] = s
	return s
}

func (s *session) setEioSID(sid string) {
	if sid == "" {
		return
	}
	s.mu.Lock()
	s.eioSID = sid
	s.mu.Unlock()
}

func (s *session) applyBuildBase(build BuildInfo, basePath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.build.Release == "" && build.Release != "" {
		s.build = build
	}
	if s.basePath == "" && basePath != "" {
		s.basePath = basePath
	}
}

// SetActiveDocumentSessionForTest marks docKey as having an open editor (tests only).
func SetActiveDocumentSessionForTest(docKey string) {
	ResetSessionsForTest()
	s := getSession("go-office-test", docKey, ParseBuild("9.3.4"), "")
	s.mu.Lock()
	s.documentOpened = true
	s.mu.Unlock()
}

func (h *Handler) issueSession(docKey string) *session {
	s := &session{
		docKey: docKey, eioSID: newSessionID(), build: h.Build, basePath: h.BasePath,
		handler: h, indexUser: 1, configEpochAtCreate: documentConfigEpoch(docKey),
	}
	coauthoringSessions.mu.Lock()
	coauthoringSessions.sessions[sessionKey(s.eioSID, docKey)] = s
	coauthoringSessions.mu.Unlock()
	return s
}

func (h *Handler) lookupSession(sid, docKey string) *session {
	coauthoringSessions.mu.RLock()
	s := coauthoringSessions.sessions[sessionKey(sid, docKey)]
	coauthoringSessions.mu.RUnlock()
	if s == nil || !s.belongsTo(h) {
		return nil
	}
	return s
}

func (s *session) belongsTo(h *Handler) bool { return s.handler == h }

func (s *session) acceptsWriterResults(h *Handler) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handler == h && s.writer && !s.fenced
}

func (s *session) setWriter(allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writer = allowed
	if allowed {
		s.closed = false
	}
}

func (s *session) setViewer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.viewer, s.closed = true, false
}

func (s *session) wasViewer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewer
}

func (s *session) noteDisconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

func (s *session) fence() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fenced, s.writer = true, false
	s.outbox = nil // do not deliver queued authoring acknowledgements to this editor
	s.signalWaitersLocked()
}

func (s *session) isFenced() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fenced
}

func (s *session) openInProgress() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openStarted || s.openActive > 0
}

func (s *session) ensureEditorSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionID == "" {
		s.sessionID = newSessionID()
	}
	return s.sessionID
}

func (s *session) resumeEditor(old *session, resumeID string) {
	opened, userID, index := old.resumeState()
	s.applyResumeState(opened, userID, index, resumeID)
}

// resumeState snapshots the fields a resuming transport inherits from this session.
func (s *session) resumeState() (bool, string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.documentOpened, s.userID, s.indexUser
}

// applyResumeState installs a resume snapshot (see resumeState) on s.
func (s *session) applyResumeState(opened bool, userID string, indexUser int, resumeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.documentOpened, s.userID, s.indexUser = opened, userID, indexUser
	s.sessionID = resumeID
}

// isRegistered reports whether the session registry still holds s, so lease
// cleanup can tell a cleared session from a live one.
func (s *session) isRegistered() bool {
	s.mu.Lock()
	sid := s.eioSID
	docKey := s.docKey
	s.mu.Unlock()
	coauthoringSessions.mu.RLock()
	defer coauthoringSessions.mu.RUnlock()
	return coauthoringSessions.sessions[sessionKey(sid, docKey)] == s
}

func (h *Handler) clearOwnedSessions() {
	coauthoringSessions.mu.Lock()
	var owned []*session
	for k, sess := range coauthoringSessions.sessions {
		if sess.belongsTo(h) {
			delete(coauthoringSessions.sessions, k)
			owned = append(owned, sess)
		}
	}
	coauthoringSessions.mu.Unlock()
	for _, sess := range owned {
		sess.cancelOpen()
	}
	h.clearWriterLeases()
}

// deleteOwnedSessions drops this handler's sessions for docKey from the
// registry and cancels any in-flight document opens on them.
func (h *Handler) deleteOwnedSessions(docKey string) {
	coauthoringSessions.mu.Lock()
	var owned []*session
	for k, sess := range coauthoringSessions.sessions {
		if sess.docKey == docKey && sess.belongsTo(h) {
			delete(coauthoringSessions.sessions, k)
			owned = append(owned, sess)
		}
	}
	coauthoringSessions.mu.Unlock()
	for _, sess := range owned {
		sess.cancelOpen()
	}
}

// ResetSessionsForTest clears in-memory coauthoring sessions (tests only).
func ResetSessionsForTest() {
	resetDocumentConfigEpochs()
	ClearAllSessions()
}

// ClearAllSessions drops all in-memory coauthoring sessions and writer leases.
func ClearAllSessions() {
	coauthoringSessions.clear()
	liveHandlers.Range(func(key, _ any) bool {
		if h, ok := key.(*Handler); ok {
			h.clearWriterLeases()
		}
		return true
	})
}

// ClearDocumentSession drops all coauthoring sessions for a document key.
// Call when a new editor page loads so polling reconnect is not confused with reload.
func ClearDocumentSession(docKey string) {
	if docKey == "" {
		return
	}
	bumpDocumentConfigEpoch(docKey)
	coauthoringSessions.deleteAllForDoc(docKey)
	liveHandlers.Range(func(key, _ any) bool {
		if h, ok := key.(*Handler); ok {
			h.ForgetDocument(docKey)
		}
		return true
	})
}

func (r *sessionRegistry) deleteAllForDoc(docKey string) {
	r.mu.Lock()
	var cancelled []*session
	for key, s := range r.sessions {
		if s.docKey == docKey {
			cancelled = append(cancelled, s)
			delete(r.sessions, key)
		}
	}
	r.mu.Unlock()
	for _, s := range cancelled {
		s.cancelOpen()
	}
}

func (r *sessionRegistry) clear() {
	r.mu.Lock()
	r.sessions = make(map[string]*session)
	r.mu.Unlock()
}

func forEachSession(docKey string, fn func(*session)) {
	coauthoringSessions.mu.RLock()
	defer coauthoringSessions.mu.RUnlock()
	for _, s := range coauthoringSessions.sessions {
		if s.docKey == docKey {
			fn(s)
		}
	}
}

// HasActiveDocumentSession reports whether a document still has an open or opening editor.
// Used to skip post-persist Editor.bin refresh while the client holds in-memory state.
func HasActiveDocumentSession(docKey string) bool {
	found := false
	forEachSession(docKey, func(s *session) {
		s.mu.Lock()
		if s.openActive > 0 || s.openStarted || (!s.closed && !s.fenced && (s.writer || s.documentOpened)) {
			found = true
		}
		s.mu.Unlock()
	})
	return found
}

func (s *session) enqueue(packets ...string) {
	s.mu.Lock()
	s.outbox = append(s.outbox, packets...)
	if s.waitCh != nil {
		close(s.waitCh)
		s.waitCh = nil
	}
	s.mu.Unlock()
}

func (s *session) drain() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.outbox) == 0 {
		return nil
	}
	out := s.outbox
	s.outbox = nil
	return out
}

func (s *session) waitForPackets(ctx context.Context, hold time.Duration) []string {
	if packets := s.drain(); len(packets) > 0 {
		return packets
	}
	if hold <= 0 {
		return nil
	}

	s.mu.Lock()
	if len(s.outbox) > 0 {
		out := s.outbox
		s.outbox = nil
		s.mu.Unlock()
		return out
	}
	if s.waitCh == nil {
		s.waitCh = make(chan struct{})
	}
	ch := s.waitCh
	gen := s.waitGen
	s.mu.Unlock()

	timer := time.NewTimer(hold)
	defer timer.Stop()

	select {
	case <-ch:
		s.mu.Lock()
		stale := s.waitGen != gen
		s.mu.Unlock()
		if stale {
			return nil
		}
		return s.drain()
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	}
}

func (s *session) isReconnectAuth(req authRequest) bool {
	if !s.documentOpened || s.sessionID == "" {
		return false
	}
	if req.SessionID == "" {
		// Current sdkjs builds omit the coauthoring sessionId when they repeat
		// packet 40 on an already-connected Engine.IO polling transport.
		return s.namespaceAck
	}
	return req.SessionID == s.sessionID
}

func (s *session) needsDocumentOpen(req authRequest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncConfigEpochLocked()
	if req.Open == nil {
		return false
	}
	if s.documentOpened || s.openStarted {
		return false
	}
	return !s.isReconnectAuth(req)
}

func (s *session) syncConfigEpochLocked() {
	current := documentConfigEpoch(s.docKey)
	if current > s.configEpochAtCreate {
		s.documentOpened = false
		s.openStarted = false
		s.configEpochAtCreate = current
	}
}

// A Socket.IO namespace is not connected until its initial 40 is accepted.
// Use CONNECT_ERROR at that point: the SDK does not deliver ordinary drop
// messages to the application before namespace connection succeeds.
func (s *session) rejectAuth(isConnect bool, code int, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	packet := closeWithReason(code, reason)
	if isConnect && !s.namespaceAck {
		packet = connectErrorPacket(code, reason)
	}
	s.outbox = append(s.outbox, packet)
	s.signalWaitersLocked()
}

func (s *session) onConnect(authData []byte, deferAuth bool) {
	req, ok := parseAuthPayload(authData)
	if ok {
		s.onConnectVerified(&req, deferAuth)
	} else {
		s.onConnectVerified(nil, deferAuth)
	}
}

func (s *session) onConnectVerified(req *authRequest, deferAuth bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncConfigEpochLocked()

	reconnect := req == nil && (s.documentOpened || s.openStarted)
	if req != nil {
		reconnect = s.isReconnectAuth(*req) || s.openStarted
	}

	// Engine.IO packet 40 is a new transport session. When the client reconnects
	// with the same coauthoring sessionId, resend auth but do not re-open the
	// document — the editor still holds in-memory state.
	s.authSent = false
	if !reconnect {
		if s.openCancel != nil {
			s.openCancel()
			s.openCancel = nil
		}
		s.documentOpened = false
		s.openStarted = false
	}
	s.waitGen++
	if s.waitCh != nil {
		close(s.waitCh)
		s.waitCh = nil
	}
	sid := s.eioSID
	if sid == "" {
		sid = defaultSessionID
	}
	s.outbox = append(s.outbox, `40{"sid":"`+sid+`"}`)
	s.namespaceAck = true
	s.outbox = append(s.outbox, serverInfoPacket(s.build))
	s.infoSent = true
	if req != nil && !deferAuth {
		s.queueAuthLocked(*req)
	}

	s.signalWaitersLocked()
}

func (s *session) onAuth(req authRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueAuthLocked(req)
	s.signalWaitersLocked()
}

func (s *session) queueAuthLocked(req authRequest) {
	userID := req.User.ID
	if userID == "" {
		userID = "user"
	}
	s.userID = fmt.Sprintf("%s%d", userID, s.indexUser)
	if !s.authSent {
		s.authSent = true
		if s.sessionID == "" {
			s.sessionID = newSessionID()
		}
		s.outbox = append(s.outbox, authResponsePackets(s.build, s.sessionID, s.indexUser, req)...)
	}
}

func (s *session) participantID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userID != "" {
		return s.userID
	}
	return fmt.Sprintf("user%d", s.indexUser)
}

func (s *session) startOpen(opener DocumentOpener, req authRequest, origin string) {
	if opener == nil || req.Open == nil {
		return
	}

	s.mu.Lock()
	if s.documentOpened || s.openStarted || s.isReconnectAuth(req) {
		s.mu.Unlock()
		return
	}
	s.openStarted = true
	s.openActive++
	s.openGen++
	gen := s.openGen
	if s.openCancel != nil {
		s.openCancel()
		s.openCancel = nil
	}
	docKey := s.docKey
	basePath := s.basePath
	open := *req.Open
	s.mu.Unlock()

	docOpenInflight.Add(1)
	go func() {
		defer docOpenInflight.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		s.mu.Lock()
		if s.openGen != gen || !s.openStarted || s.fenced {
			s.openActive--
			s.mu.Unlock()
			cancel()
			return
		}
		s.openCancel = cancel
		s.mu.Unlock()
		defer func() {
			cancel()
			s.mu.Lock()
			s.openActive--
			if s.openGen == gen {
				s.openCancel = nil
				s.openStarted = false
			}
			s.mu.Unlock()
		}()
		packets, err := opener.Open(ctx, origin, basePath, docKey, open)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if pkt, perr := documentOpenPacket(open.Command, "error", err.Error()); perr == nil {
				s.enqueue(pkt)
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		if len(packets) > 0 {
			s.mu.Lock()
			if !s.authSent {
				s.authSent = true
				if s.sessionID == "" {
					s.sessionID = newSessionID()
				}
				authPkts := authResponsePackets(s.build, s.sessionID, s.indexUser, req)
				s.mu.Unlock()
				packets = append(authPkts, packets...)
			} else {
				s.mu.Unlock()
			}
			s.enqueue(packets...)
			s.mu.Lock()
			s.documentOpened = true
			s.mu.Unlock()
		}
	}()
}

func (s *session) cancelOpen() {
	s.mu.Lock()
	cancel := s.openCancel
	s.openCancel = nil
	s.openStarted = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *session) signalWaitersLocked() {
	if s.waitCh != nil {
		close(s.waitCh)
		s.waitCh = nil
	}
}

func newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return defaultSessionID
	}
	return hex.EncodeToString(b[:])
}

func authResponsePackets(build BuildInfo, sessionID string, indexUser int, req authRequest) []string {
	now := time.Now().UnixMilli()
	userID := req.User.ID
	if userID == "" {
		userID = "user"
	}
	username := req.User.Username
	if username == "" {
		username = userID
	}
	participants := []any{
		map[string]any{
			"id":                 fmt.Sprintf("%s%d", userID, indexUser),
			"idOriginal":         userID,
			"username":           username,
			"indexUser":          indexUser,
			"view":               req.Mode == "view",
			"connectionId":       sessionID,
			"isCloseCoAuthoring": false,
		},
	}

	changes, _ := socketMessage(map[string]any{
		"type":    "authChanges",
		"changes": []any{},
	})
	auth, _ := socketMessage(map[string]any{
		"type":               "auth",
		"result":             1,
		"sessionId":          sessionID,
		"sessionTimeConnect": now,
		"participants":       participants,
		"locks":              map[string]any{},
		"indexUser":          indexUser,
		"hasForgotten":       false,
		"buildVersion":       build.BuildVersion,
		"buildNumber":        build.BuildNumber,
		"licenseType":        handshakeOK,
		// Empty string selects sdkjs browser Hunspell (wasm) rather than the legacy Node
		// /spellchecker/ service referenced by g_cAscSpellCheckUrl in full Document Server.
		"g_cAscSpellCheckUrl": "",
		"settings": map[string]any{
			"binaryChanges":           false,
			"websocketMaxPayloadSize": 1572864,
			"maxChangesSize":          157286400,
			"reconnection": map[string]any{
				"attempts": 50,
				"delay":    2000,
			},
		},
		"openedAt": now,
	})
	return []string{changes, auth}
}
