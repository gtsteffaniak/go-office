package ws

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

type openCmd struct {
	Command string `json:"c"`
	ID      string `json:"id"`
	Format  string `json:"format"`
	URL     string `json:"url"`
	Title   string `json:"title"`
}

type authUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type authRequest struct {
	Type                string   `json:"type"`
	DocID               string   `json:"docid"`
	User                authUser `json:"user"`
	Mode                string   `json:"mode"`
	Open                *openCmd `json:"openCmd"`
	SessionID           string   `json:"sessionId"`
	IsCloseCoauthoring  bool     `json:"isCloseCoAuthoring"`
	DocumentCallbackURL string   `json:"documentCallbackUrl"`
	CallbackURL         string   `json:"callbackUrl"`
	Token               string   `json:"token"`
}

// IntegratorCallbackURL returns the editor callback URL from coauthoring auth.
func (r authRequest) IntegratorCallbackURL() string {
	if r.DocumentCallbackURL != "" {
		return r.DocumentCallbackURL
	}
	return r.CallbackURL
}

func verifyAuthJWT(secret []byte, token, docKey string) error {
	_, err := authClaims(secret, token, docKey)
	return err
}

func authClaims(secret []byte, token, docKey string) (jwt.MapClaims, error) {
	if len(secret) == 0 {
		return nil, nil
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("coauthoring: missing jwt")
	}
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("coauthoring: unexpected signing method")
		}
		return secret, nil
	})
	if err != nil || !parsed.Valid {
		return nil, fmt.Errorf("coauthoring: invalid jwt: %w", err)
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("coauthoring: invalid claims")
	}
	if docKey != "" {
		doc, _ := claims["document"].(map[string]any)
		if key, _ := doc["key"].(string); key != docKey {
			return nil, fmt.Errorf("coauthoring: jwt document key mismatch or missing")
		}
	}
	return claims, nil
}

// authorizeEditorAuth binds the live session to editor permissions and identity
// when those are supplied in a signed configuration. Routing from an unsigned
// auth message cannot substitute for an integrator's signed callback.
func authorizeEditorAuth(secret []byte, req authRequest, docKey string) (authRequest, error) {
	if (req.DocID != "" && req.DocID != docKey) ||
		(req.Open != nil && req.Open.ID != "" && req.Open.ID != docKey) {
		return req, fmt.Errorf("coauthoring: document key mismatch")
	}
	claims, err := authClaims(secret, req.Token, docKey)
	if err != nil || claims == nil {
		return req, err
	}

	req.CallbackURL, req.DocumentCallbackURL = "", ""
	if editor, ok := claims["editorConfig"].(map[string]any); ok {
		if user, ok := editor["user"].(map[string]any); ok {
			if id, ok := user["id"].(string); ok && id != "" {
				if id != req.User.ID {
					return req, fmt.Errorf("coauthoring: user does not match signed editor config")
				}
			}
		}
		if mode, ok := editor["mode"].(string); ok && strings.EqualFold(mode, "view") {
			req.Mode = "view"
		}
		req.CallbackURL, _ = editor["callbackUrl"].(string)
	}
	if document, ok := claims["document"].(map[string]any); ok {
		if perms, ok := document["permissions"].(map[string]any); ok {
			if edit, ok := perms["edit"].(bool); ok && !edit {
				req.Mode = "view"
			}
		}
		if req.Open != nil {
			if src, ok := document["url"].(string); ok && src != "" {
				req.Open.URL = src
			}
			if ext, ok := document["fileType"].(string); ok && ext != "" {
				req.Open.Format = ext
			}
		}
	}
	return req, nil
}

func parseAuthPayload(raw []byte) (authRequest, bool) {
	if len(raw) == 0 {
		return authRequest{}, false
	}
	var req authRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.Type != "auth" {
		return authRequest{}, false
	}
	return req, true
}

func parseAuthPacket(packet string) (authRequest, bool) {
	if strings.HasPrefix(packet, "40") && len(packet) > 2 {
		return parseAuthPayload(connectAuthData(packet))
	}
	if !strings.HasPrefix(packet, "42") {
		return authRequest{}, false
	}
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(packet[2:]), &parts); err != nil || len(parts) < 2 {
		return authRequest{}, false
	}
	var event string
	if err := json.Unmarshal(parts[0], &event); err != nil || event != "message" {
		return authRequest{}, false
	}
	var req authRequest
	if err := json.Unmarshal(parts[1], &req); err != nil || req.Type != "auth" {
		return authRequest{}, false
	}
	return req, true
}
