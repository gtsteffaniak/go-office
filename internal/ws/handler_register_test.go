package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type mockSessionRegistrar struct {
	mu    sync.Mutex
	calls []struct {
		key, callback, fileType, docURL string
	}
}

func (m *mockSessionRegistrar) FlushDocument(context.Context, string, string, bool) error {
	return nil
}

func (m *mockSessionRegistrar) RegisterDocumentSession(docKey, callbackURL, fileType, documentURL, userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, struct {
		key, callback, fileType, docURL string
	}{docKey, callbackURL, fileType, documentURL})
	_ = userID
}

func TestHandlerRegisterDocumentSessionOnAuth(t *testing.T) {
	ResetSessionsForTest()
	reg := &mockSessionRegistrar{}
	h := NewWithOptions(HandlerOptions{
		Version:  "9.3.4-hotfix.1",
		CacheDir: t.TempDir(),
		Saver:    reg,
	})
	h.PollHold = 0

	docKey := "integrator-key"
	open := httptest.NewRecorder()
	h.ServePath(open, httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil), "/doc/"+docKey+"/c")
	var hello struct {
		SID string `json:"sid"`
	}
	if err := json.Unmarshal(open.Body.Bytes()[1:], &hello); err != nil || hello.SID == "" {
		t.Fatalf("handshake: %q, %v", open.Body.String(), err)
	}
	sid := hello.SID
	authBody := `42["message",{"type":"auth","docid":"` + docKey + `","documentCallbackUrl":"http://host/callback","user":{"id":"u1"},"openCmd":{"c":"open","id":"` + docKey + `","format":"xlsx","url":"http://host/view"}}]`
	req := httptest.NewRequest("POST", "/?EIO=4&transport=polling&sid="+sid, strings.NewReader(authBody))
	h.ServePath(httptest.NewRecorder(), req, "/doc/"+docKey+"/c")

	// A second transport must not overwrite the first author's callback, URL or format.
	open = httptest.NewRecorder()
	h.ServePath(open, httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil), "/doc/"+docKey+"/c")
	if err := json.Unmarshal(open.Body.Bytes()[1:], &hello); err != nil || hello.SID == "" || hello.SID == sid {
		t.Fatalf("second handshake: %q, %v", open.Body.String(), err)
	}
	other := strings.NewReplacer("http://host/callback", "http://other/callback", "http://host/view", "http://other/view", "u1", "u2").Replace(authBody)
	h.ServePath(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/?EIO=4&transport=polling&sid="+hello.SID, strings.NewReader(other)), "/doc/"+docKey+"/c")
	refusal := httptest.NewRecorder()
	h.ServePath(refusal, httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=polling&sid="+hello.SID, nil), "/doc/"+docKey+"/c")
	if !strings.Contains(refusal.Body.String(), `"code":4004`) {
		t.Fatalf("second editor was not refused: %q", refusal.Body.String())
	}

	reg.mu.Lock()
	defer reg.mu.Unlock()
	if len(reg.calls) != 1 {
		t.Fatalf("RegisterDocumentSession calls = %d, want 1", len(reg.calls))
	}
	call := reg.calls[0]
	if call.key != docKey || call.callback != "http://host/callback" || call.fileType != "xlsx" || call.docURL != "http://host/view" {
		t.Fatalf("unexpected registration: %+v", call)
	}
}
