package ws_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/quantumx-apps/go-office/internal/changes"
	"github.com/quantumx-apps/go-office/internal/ws"
)

const writePacket = `42["message",{"type":"saveChanges","changes":["marker"]}]`
const lockPacket = `42["message",{"type":"getLock","block":[{"sheetId":"2","guid":"A2","type":1}]}]`
const forcePacket = `42["message",{"type":"forceSaveStart"}]`

var resumeSession = regexp.MustCompile(`"sessionId":"([^"]+)"`)

func postWriterPacket(h *ws.Handler, key, sid, packet string) string {
	rec := httptest.NewRecorder()
	h.ServePath(rec, httptest.NewRequest(http.MethodPost, "/?EIO=4&transport=polling&sid="+sid, strings.NewReader(packet)), "/doc/"+key+"/c")
	return rec.Body.String()
}

func authWriter(t *testing.T, h *ws.Handler, key, sid, user, mode, resume string) string {
	t.Helper()
	payload := map[string]any{
		"type": "auth", "docid": key, "mode": mode,
		"user":      map[string]string{"id": user, "username": user},
		"sessionId": resume,
	}
	var encoded bytes.Buffer
	if err := json.NewEncoder(&encoded).Encode([]any{"message", payload}); err != nil {
		t.Fatal(err)
	}
	postWriterPacket(h, key, sid, "42"+strings.TrimSpace(encoded.String()))
	return pollingGet(t, h, key, sid)
}

func primeWriter(t *testing.T, h *ws.Handler, key, user string) string {
	t.Helper()
	sid := handshakeSID(t, h, key)
	if output := authWriter(t, h, key, sid, user, "edit", ""); !strings.Contains(output, `"type":"auth"`) {
		t.Fatalf("writer %q failed auth on %q: %s", user, key, output)
	}
	return sid
}

func mustDenyWriter(t *testing.T, body string) {
	t.Helper()
	if !strings.Contains(body, `"type":"drop"`) || !strings.Contains(body, `"code":4004`) || !strings.Contains(body, `"description":`) {
		t.Fatalf("expected explicit access refusal, got %s", body)
	}
}

func mustRefuseConnect(t *testing.T, body string, code int) {
	t.Helper()
	if !strings.HasPrefix(body, "44") || strings.Contains(body, "\x1e") {
		t.Fatalf("initial refusal must be a Socket.IO CONNECT_ERROR only: %q", body)
	}
	var refusal struct {
		Message string `json:"message"`
		Data    struct {
			Code        int    `json:"code"`
			Description string `json:"description"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body[2:]), &refusal); err != nil {
		t.Fatalf("decode CONNECT_ERROR: %v", err)
	}
	if refusal.Data.Code != code || refusal.Message == "" || refusal.Message != refusal.Data.Description {
		t.Fatalf("CONNECT_ERROR must carry the SDK's code and description: %+v", refusal)
	}
}

func TestSingleWriterRefusesInitialSocketIOConnectWithoutAdmittingWriter(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	opener := newHookOpener()
	saver := &recordingSaver{}
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", CacheDir: cache, Saver: saver, OpenHook: opener})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	const key = "same-fixture"
	alice := primeWriter(t, h, key, "alice")
	bob := handshakeSID(t, h, key)
	packet := `40{"data":{"type":"auth","docid":"same-fixture","mode":"edit","user":{"id":"bob"},"openCmd":{"c":"open","id":"same-fixture","format":"xlsx","url":"http://localhost/sample.xlsx"}}}`
	postWriterPacket(h, key, bob, packet)
	refusal := pollingGet(t, h, key, bob)
	mustRefuseConnect(t, refusal, 4004)
	if !strings.Contains(refusal, "active editor") || opener.count(key) != 0 {
		t.Fatalf("busy editor must receive a reason without opening a new document: %s", refusal)
	}
	postWriterPacket(h, key, bob, writePacket)
	mustDenyWriter(t, pollingGet(t, h, key, bob))
	if n, err := changes.Count(filepath.Join(cache, key)); err != nil || n != 0 {
		t.Fatalf("refused client modified journal: count=%d err=%v", n, err)
	}
	postWriterPacket(h, key, alice, lockPacket)
	if out := pollingGet(t, h, key, alice); !strings.Contains(out, `"user":"alice1"`) {
		t.Fatalf("first editor lost the lease: %s", out)
	}
}

func TestSingleWriterPollingLeaseAndResume(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	saver := &recordingSaver{}
	delay := time.Hour
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", Saver: saver, CacheDir: cache, SaveDelay: &delay})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	key := "workbook-revision"
	alice := handshakeSID(t, h, key)
	auth := authWriter(t, h, key, alice, "alice", "edit", "")
	parts := resumeSession.FindStringSubmatch(auth)
	if len(parts) != 2 || parts[1] == "" {
		t.Fatalf("missing opaque coauthoring session ID: %s", auth)
	}
	resume := parts[1]
	// Reauth on the same transport does not destroy its ability to write.
	if out := authWriter(t, h, key, alice, "alice", "edit", ""); strings.Contains(out, `"type":"drop"`) {
		t.Fatalf("same SID reauth refused: %s", out)
	}
	bob := handshakeSID(t, h, key)
	mustDenyWriter(t, authWriter(t, h, key, bob, "bob", "edit", ""))
	for _, packet := range []string{lockPacket, writePacket, forcePacket} {
		postWriterPacket(h, key, bob, packet)
		mustDenyWriter(t, pollingGet(t, h, key, bob))
	}
	// A previously admitted view-only client may not request a mutation.
	viewKey := "read-only-revision"
	view := handshakeSID(t, h, viewKey)
	if out := authWriter(t, h, viewKey, view, "viewer", "view", ""); !strings.Contains(out, `"view":true`) {
		t.Fatalf("read-only session did not stay read-only: %s", out)
	}
	postWriterPacket(h, viewKey, view, writePacket)
	mustDenyWriter(t, pollingGet(t, h, viewKey, view))
	duplicate := handshakeSID(t, h, key)
	mustDenyWriter(t, authWriter(t, h, key, duplicate, "alice", "edit", ""))
	if got, err := changes.Count(filepath.Join(cache, key)); got != 0 || err != nil {
		t.Fatalf("denied clients changed journal: %d (%v)", got, err)
	}
	if got, err := changes.Count(filepath.Join(cache, viewKey)); got != 0 || err != nil {
		t.Fatalf("read-only client changed journal: %d (%v)", got, err)
	}
	if n := len(saver.flushCalls()); n != 0 {
		t.Fatalf("denied clients triggered %d flushes", n)
	}

	newAlice := handshakeSID(t, h, key)
	resumed := authWriter(t, h, key, newAlice, "alice", "edit", resume)
	newParts := resumeSession.FindStringSubmatch(resumed)
	if len(newParts) != 2 || newParts[1] != resume {
		t.Fatalf("logical editor must keep its opaque coauthoring ID across transports: %s", resumed)
	}
	postWriterPacket(h, key, alice, writePacket)
	mustDenyWriter(t, pollingGet(t, h, key, alice))
	postWriterPacket(h, key, newAlice, lockPacket)
	if out := pollingGet(t, h, key, newAlice); !strings.Contains(out, `"user":"alice1"`) {
		t.Fatalf("resumed author cannot lock: %s", out)
	}
	postWriterPacket(h, key, newAlice, `42["message",{"type":"close"}]`)
	bob2 := primeWriter(t, h, key, "bob")
	replay := handshakeSID(t, h, key)
	mustDenyWriter(t, authWriter(t, h, key, replay, "alice", "edit", resume))
	postWriterPacket(h, key, newAlice, writePacket)
	mustDenyWriter(t, pollingGet(t, h, key, newAlice))
	postWriterPacket(h, key, bob2, writePacket)
	if count, err := changes.Count(filepath.Join(cache, key)); count != 1 || err != nil {
		t.Fatalf("only new writer should append: %d (%v)", count, err)
	}
}

func TestSingleWriterPreservesPendingAfterFailedFlush(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	saver := &recordingSaver{err: fmt.Errorf("convert: x2t: exit status 80")}
	delay := 0 * time.Second
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", CacheDir: cache, Saver: saver, SaveDelay: &delay})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	key := "pending-revision"
	sid := primeWriter(t, h, key, "alice")
	postWriterPacket(h, key, sid, writePacket)
	for end := time.Now().Add(time.Second); time.Now().Before(end) && len(saver.flushCalls()) == 0; {
		time.Sleep(time.Millisecond)
	}
	if len(saver.flushCalls()) == 0 {
		t.Fatal("owner write did not schedule flush")
	}
	postWriterPacket(h, key, sid, "1")
	bob := handshakeSID(t, h, key)
	mustDenyWriter(t, authWriter(t, h, key, bob, "bob", "edit", ""))
	if count, err := changes.Count(filepath.Join(cache, key)); count != 1 || err != nil {
		t.Fatalf("failed conversion must not erase pending journal or grant a new writer: %d (%v)", count, err)
	}
}

// A vanished tab may not send a disconnect packet. A clean idle owner can be
// replaced, but its original transport must not be able to append after that.
func TestSingleWriterIdleHandoffFencesPreviousTransport(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	delay := time.Hour
	idle := 35 * time.Millisecond
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", CacheDir: cache, Saver: &recordingSaver{}, SaveDelay: &delay, WriterIdleTimeout: idle})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	key := "idle-revision"
	old := primeWriter(t, h, key, "alice")
	time.Sleep(2 * idle)
	newWriter := primeWriter(t, h, key, "bob")
	postWriterPacket(h, key, old, writePacket)
	mustDenyWriter(t, pollingGet(t, h, key, old))
	postWriterPacket(h, key, newWriter, writePacket)
	if count, err := changes.Count(filepath.Join(cache, key)); count != 1 || err != nil {
		t.Fatalf("only current owner can write: count=%d err=%v", count, err)
	}
}

func TestSingleWriterUnknownTransportDoesNotWrite(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	saver := &recordingSaver{}
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", CacheDir: cache, Saver: saver})
	t.Cleanup(h.Stop)
	rec := httptest.NewRecorder()
	h.ServePath(rec, httptest.NewRequest(http.MethodPost, "/?EIO=4&transport=polling&sid=not-issued", strings.NewReader(writePacket)), "/doc/test-doc/c")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Session ID unknown") {
		t.Fatalf("unexpected unknown transport response: %d %s", rec.Code, rec.Body.String())
	}
	if n, err := changes.Count(filepath.Join(cache, "test-doc")); n != 0 || err != nil {
		t.Fatalf("unexpected pending edits: %d %v", n, err)
	}
	if n := len(saver.flushCalls()); n != 0 {
		t.Fatalf("unexpected flushes: %d", n)
	}
}

func TestSingleWriterConcurrentJoinAdmitsExactlyOne(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	delay := time.Hour
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", CacheDir: cache, Saver: &recordingSaver{}, SaveDelay: &delay})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	key := "race-revision"
	a, b := handshakeSID(t, h, key), handshakeSID(t, h, key)
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	done := make(chan string, 2)
	for _, author := range []struct{ sid, user string }{{a, "alice"}, {b, "bob"}} {
		go func() {
			ready <- struct{}{}
			<-start
			postWriterPacket(h, key, author.sid, fmt.Sprintf(`42["message",{"type":"auth","docid":%q,"mode":"edit","user":{"id":%q}}]`, key, author.user))
			done <- author.sid
		}()
	}
	<-ready
	<-ready
	close(start)
	<-done
	<-done
	winners := 0
	for _, sid := range []string{a, b} {
		out := pollingGet(t, h, key, sid)
		if strings.Contains(out, `"type":"auth"`) {
			winners++
		} else {
			mustDenyWriter(t, out)
		}
		postWriterPacket(h, key, sid, writePacket)
	}
	if winners != 1 {
		t.Fatalf("expected exactly one concurrent editor, got %d", winners)
	}
	if n, err := changes.Count(filepath.Join(cache, key)); n != 1 || err != nil {
		t.Fatalf("expected only one edit from two contenders, got %d (%v)", n, err)
	}
}

func TestSingleWriterRejectedReauthRequiresValidIdentityBeforeWriting(t *testing.T) {
	ws.ResetSessionsForTest()
	cache := t.TempDir()
	delay := time.Hour
	h := ws.NewWithOptions(ws.HandlerOptions{Version: "9.3.4", CacheDir: cache, Saver: &recordingSaver{}, SaveDelay: &delay})
	h.PollHold = 0
	t.Cleanup(h.Stop)
	key := "reauth-revision"
	sid := primeWriter(t, h, key, "alice")
	mustDenyWriter(t, authWriter(t, h, key, sid, "bob", "edit", ""))
	postWriterPacket(h, key, sid, writePacket)
	mustDenyWriter(t, pollingGet(t, h, key, sid))
	if n, err := changes.Count(filepath.Join(cache, key)); n != 0 || err != nil {
		t.Fatalf("rejected identity wrote to journal: %d (%v)", n, err)
	}
	if out := authWriter(t, h, key, sid, "alice", "edit", ""); strings.Contains(out, `"type":"drop"`) {
		t.Fatalf("original identity could not restore its authorization: %s", out)
	}
	postWriterPacket(h, key, sid, writePacket)
	if n, err := changes.Count(filepath.Join(cache, key)); n != 1 || err != nil {
		t.Fatalf("restored owner did not write: %d (%v)", n, err)
	}
}
