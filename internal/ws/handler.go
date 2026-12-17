package ws

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultPollHold = 2 * time.Second

// DocumentOpener opens or converts a document for coauthoring.
type DocumentOpener interface {
	Open(ctx context.Context, origin, basePath, docKey string, cmd openCmd) ([]string, error)
}

// Handler serves ONLYOFFICE coauthoring endpoints at /doc/{key}/c/.
type Handler struct {
	Version           string
	Build             BuildInfo
	BasePath          string
	Logger            *slog.Logger
	Debug             bool
	PollHold          time.Duration
	PublicOrigin      string
	JWTSecret         []byte
	Opener            *Opener
	openHook          DocumentOpener
	Scheduler         *saveScheduler
	saver             DocumentSaver
	cacheDir          string
	writersMu         sync.Mutex
	writers           map[string]*writerLease
	writerIdleTimeout time.Duration
}

// HandlerOptions configures a coauthoring handler.
type HandlerOptions struct {
	Version                string
	BasePath               string
	Logger                 *slog.Logger
	Debug                  bool
	PollHold               *time.Duration
	PublicOrigin           string
	JWTSecret              []byte
	Opener                 *Opener
	OpenHook               DocumentOpener
	CacheDir               string
	Saver                  DocumentSaver
	SaveDelay              *time.Duration
	ForceSaveFallbackDelay *time.Duration
	WriterIdleTimeout      time.Duration
}

// liveHandlers tracks handlers created through New so package-level session
// clears (ClearDocumentSession, ClearAllSessions) can also drop their writer
// leases. Stop unregisters a handler.
var liveHandlers sync.Map // map[*Handler]struct{}

func New(version string, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		Version:           version,
		Build:             ParseBuild(version),
		Logger:            logger,
		PollHold:          defaultPollHold,
		writerIdleTimeout: defaultWriterIdleTimeout,
	}
	liveHandlers.Store(h, struct{}{})
	return h
}

// NewWithOptions creates a coauthoring handler.
func NewWithOptions(opts HandlerOptions) *Handler {
	h := New(opts.Version, opts.Logger)
	h.Debug = opts.Debug
	h.BasePath = opts.BasePath
	if opts.PollHold != nil {
		h.PollHold = *opts.PollHold
	}
	h.PublicOrigin = opts.PublicOrigin
	h.JWTSecret = opts.JWTSecret
	h.Opener = opts.Opener
	h.openHook = opts.OpenHook
	h.saver = opts.Saver
	h.cacheDir = opts.CacheDir
	if opts.WriterIdleTimeout > 0 {
		h.writerIdleTimeout = opts.WriterIdleTimeout
	}
	if opts.Saver != nil && opts.CacheDir != "" {
		h.Scheduler = newSaveScheduler(opts.CacheDir, opts.Saver, opts.Logger, opts.SaveDelay, opts.ForceSaveFallbackDelay)
		h.Scheduler.handler = h
	}
	return h
}

func (h *Handler) registerDocumentSession(docKey string, req authRequest) {
	if h.saver == nil {
		return
	}
	reg, ok := h.saver.(DocumentSessionRegistrar)
	if !ok {
		return
	}
	fileType := ""
	documentURL := ""
	if req.Open != nil {
		fileType = req.Open.Format
		documentURL = req.Open.URL
	}
	userID := req.User.ID
	if userID == "" {
		userID = "user"
	}
	reg.RegisterDocumentSession(docKey, req.IntegratorCallbackURL(), fileType, documentURL, userID)
}

// documentSourceResolver is implemented by hosts that register an authoritative
// revision before the editor connects. A client cannot substitute a different
// document as the starting editor bytes for that registered storage mapping.
type documentSourceResolver interface {
	RegisteredDocumentSource(docKey string) (url, fileType string, found bool)
}

func (h *Handler) matchesRegisteredSource(docKey string, req authRequest) bool {
	resolver, ok := h.saver.(documentSourceResolver)
	if !ok || req.Open == nil {
		return true
	}
	src, ext, found := resolver.RegisteredDocumentSource(docKey)
	return !found || ((src == "" || src == req.Open.URL) &&
		(ext == "" || req.Open.Format == "" || strings.EqualFold(strings.TrimPrefix(ext, "."), strings.TrimPrefix(req.Open.Format, "."))))
}

func (h *Handler) documentOpener() DocumentOpener {
	if h.openHook != nil {
		return h.openHook
	}
	return h.Opener
}

// Match reports whether path is a coauthoring route:
// /doc/{key}/c/... or /{version}/doc/{key}/c/...
func Match(path string) (key string, ok bool) {
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[0] == "doc" && parts[2] == "c" {
		return parts[1], true
	}
	if len(parts) >= 4 && parts[1] == "doc" && parts[3] == "c" {
		return parts[2], true
	}
	return "", false
}

// ServeHTTP implements http.Handler using the request URL path.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.ServePath(w, r, r.URL.Path)
}

// ServePath handles coauthoring for a path relative to the document server mount.
func (h *Handler) ServePath(w http.ResponseWriter, r *http.Request, path string) {
	key, ok := Match(strings.Trim(path, "/"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	if h.Debug && !IsCoauthoringPollingCheck(r) {
		h.Logger.Debug("coauthoring",
			"method", r.Method,
			"path", path,
			"key", key,
			"transport", r.URL.Query().Get("transport"),
		)
	}

	if r.URL.Query().Get("transport") == "polling" {
		h.servePolling(w, r, key)
		return
	}

	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket coauthoring not implemented yet", http.StatusNotImplemented)
		return
	}

	http.NotFound(w, r)
}

func (h *Handler) pollHoldDuration() time.Duration {
	return h.PollHold
}

func (h *Handler) servePolling(w http.ResponseWriter, r *http.Request, docKey string) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	sid := strings.TrimSpace(r.URL.Query().Get("sid"))
	if r.Method == http.MethodGet && sid == "" {
		sess := h.issueSession(docKey)
		_, _ = w.Write([]byte(`0{"sid":"` + sess.eioSID + `","upgrades":[],"pingInterval":25000,"pingTimeout":20000}`))
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	sess := h.lookupSession(sid, docKey)
	if sess == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":1,"message":"Session ID unknown"}`))
		return
	}
	if r.Method == http.MethodPost {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
		if err != nil {
			http.Error(w, "invalid polling payload", http.StatusBadRequest)
			return
		}
		if h.Debug {
			h.Logger.Debug("coauthoring message", "key", docKey, "types", packetTypes(parsePostPackets(string(body))))
		}
		lease := h.acquireLease(docKey)
		defer lease.mu.Unlock()
		h.touchWriter(lease, sess, time.Now())
		for _, packet := range parsePostPackets(string(body)) {
			switch {
			case packet == "1" || packet == "41":
				h.disconnectEditor(lease, sess)
				_, _ = w.Write([]byte("ok"))
				return
			case strings.HasPrefix(packet, "40"), strings.HasPrefix(packet, "42"):
				if rawAuth, ok := parseAuthPacket(packet); ok {
					isConnect := strings.HasPrefix(packet, "40")
					req, err := authorizeEditorAuth(h.JWTSecret, rawAuth, docKey)
					if err != nil {
						if lease.owner == sess {
							h.detachWriter(lease)
						}
						h.Logger.Warn("coauthoring auth rejected", "key", docKey, "err", err)
						sess.rejectAuth(isConnect, closeCodeJWTError, "Editor authorization failed.")
						_, _ = w.Write([]byte("ok"))
						return
					}
					origin := CoauthoringOrigin(h.PublicOrigin, r)
					if reason := h.admitEditor(lease, sess, &req, origin); reason != "" {
						if lease.owner == sess {
							h.detachWriter(lease)
						}
						h.Logger.Info("coauthoring admission refused", "key", docKey, "reason", reason)
						sess.rejectAuth(isConnect, closeCodeAccessDeny, reason)
						_, _ = w.Write([]byte("ok"))
						return
					}
					open := sess.needsDocumentOpen(req)
					if isConnect {
						sess.onConnectVerified(&req, open)
					} else if !open {
						sess.onAuth(req)
					}
					if open {
						sess.startOpen(h.documentOpener(), req, origin)
					}
					continue
				}
				if strings.HasPrefix(packet, "40") {
					sess.onConnectVerified(nil, false)
				} else if msg, ok := parseSocketMessage(packet); ok {
					if messageType(msg) == "close" {
						h.disconnectEditor(lease, sess)
						_, _ = w.Write([]byte("ok"))
						return
					}
					h.dispatchEditorMessage(lease, sess, msg, r)
				}
			}
		}
		_, _ = w.Write([]byte("ok"))
		return
	}

	lease := h.acquireLease(docKey)
	h.touchWriter(lease, sess, time.Now())
	lease.mu.Unlock()
	if packets := sess.waitForPackets(r.Context(), h.pollHoldDuration()); len(packets) > 0 {
		if h.Debug && h.Logger != nil {
			h.Logger.Debug("coauthoring send", "key", docKey, "types", packetTypes(packets), "detail", summarizeOutboundPackets(packets))
		}
		_, _ = w.Write([]byte(joinPackets(packets)))
		return
	}

	_, _ = w.Write([]byte("6"))
}
