package proxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type providerSessionKey struct{}

const aisenseUserAgent = "aisense/1.0"

// OpenCode Go documents session affinity for other coding agents:
// https://opencode.ai/v2/docs/console/go/#where-can-i-use-it
// Its client shares affinity across turns and related requests:
// https://github.com/anomalyco/opencode/blob/dev/packages/core/src/session/model-request.ts
func openCodeEndpoint(address string) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return host == "opencode.ai" || strings.HasSuffix(host, ".opencode.ai")
}

func (p *Proxy) hasProviderSessionUpstream() bool {
	for _, up := range p.Cfg.Get().Upstreams {
		if up != nil && up.Enabled && p.providerSessionRequired(up) {
			return true
		}
	}
	return false
}

// Capture affinity before any model/body/protocol adaptations. The immutable
// context value is shared by all aliases, credentials and parallel attempts.
func withProviderSession(r *http.Request, body []byte, clientScope string) (*http.Request, error) {
	if id, _ := r.Context().Value(providerSessionKey{}).(string); id != "" {
		return r, nil
	}
	id := ""
	for _, header := range []string{
		"X-Opencode-Session", "X-Aisense-Session", "X-Session-Affinity", "X-Session-Id", "Session-Id", "Session_id",
		"X-Opencode-Parent-Session-Id", "X-Parent-Session-Id", "X-Opencode-Session-Id", "X-Conversation-Id",
	} {
		if id = strings.TrimSpace(r.Header.Get(header)); id != "" {
			break
		}
	}
	var root []byte
	if id == "" {
		id, root = bodySessionIdentity(body)
	}
	if id != "" {
		if len(id) > 1024 || strings.ContainsAny(id, "\r\n\x00") {
			return nil, fmt.Errorf("invalid conversation session ID")
		}
	} else if len(root) > 0 {
		// The affinity header contains an opaque digest, not the local client
		// key or conversation text. History growth and model changes retain it.
		hash := hmac.New(sha256.New, []byte(clientScope))
		hash.Write([]byte("aisense/opencode/conversation/v1\x00"))
		hash.Write(root)
		id = "ses_" + hex.EncodeToString(hash.Sum(nil))
	} else {
		// Detached checks without a conversation each get a new opaque ID.
		var entropy [32]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, fmt.Errorf("could not create conversation session ID")
		}
		id = "ses_" + hex.EncodeToString(entropy[:])
	}
	return r.WithContext(context.WithValue(r.Context(), providerSessionKey{}, id)), nil
}

type sessionMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func bodySessionIdentity(body []byte) (string, []byte) {
	var request struct {
		Metadata struct {
			SessionID      string `json:"session_id"`
			ConversationID string `json:"conversation_id"`
		} `json:"metadata"`
		Conversation json.RawMessage  `json:"conversation"`
		Messages     []sessionMessage `json:"messages"`
		Input        json.RawMessage  `json:"input"`
	}
	if json.Unmarshal(body, &request) != nil {
		return "", nil
	}
	for _, id := range []string{request.Metadata.SessionID, request.Metadata.ConversationID} {
		if id = strings.TrimSpace(id); id != "" {
			return id, nil
		}
	}
	var conversation string
	if json.Unmarshal(request.Conversation, &conversation) != nil {
		var object struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(request.Conversation, &object) == nil {
			conversation = object.ID
		}
	}
	if conversation = strings.TrimSpace(conversation); conversation != "" {
		return conversation, nil
	}
	messages := request.Messages
	if len(messages) == 0 {
		var text string
		if json.Unmarshal(request.Input, &text) == nil && text != "" {
			return "", canonicalSessionRoot(request.Input)
		}
		_ = json.Unmarshal(request.Input, &messages)
	}
	for _, message := range messages {
		if message.Role == "user" && len(message.Content) > 0 && string(message.Content) != "null" {
			return "", canonicalSessionRoot(message.Content)
		}
	}
	return "", nil
}

func canonicalSessionRoot(raw json.RawMessage) []byte {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return nil
	}
	if value == nil {
		return nil
	}
	// Text strings and text-part arrays represent the same conversation root
	// when a probe changes between OpenAI, Responses and Messages adapters.
	if parts, ok := value.([]any); ok {
		if len(parts) == 0 {
			return nil
		}
		var text strings.Builder
		plain := true
		for _, item := range parts {
			part, ok := item.(map[string]any)
			kind, _ := part["type"].(string)
			content, isText := part["text"].(string)
			if !ok || (kind != "text" && kind != "input_text") || !isText {
				plain = false
				break
			}
			text.WriteString(content)
		}
		if plain {
			value = text.String()
		}
	}
	if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
		return nil
	}
	canonical, _ := json.Marshal(value)
	return canonical
}

func requestSessionScope(req *http.Request) string {
	scope := strings.TrimSpace(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
	if scope == "" {
		scope = req.Header.Get("X-Api-Key")
	}
	return scope
}

func openCodeHeaders(req *http.Request, body []byte) (*http.Request, error) {
	prepared, err := withProviderSession(req, body, requestSessionScope(req))
	if err != nil {
		return nil, err
	}
	id, _ := prepared.Context().Value(providerSessionKey{}).(string)
	prepared.Header.Set("X-Opencode-Session", id)
	if prepared.Header.Get("X-Opencode-Client") == "" {
		prepared.Header.Set("X-Opencode-Client", "aisense")
	}
	ua := strings.ToLower(strings.TrimSpace(prepared.Header.Get("User-Agent")))
	generic := ua == ""
	for _, prefix := range []string{"go-http-client", "python-urllib", "python-requests", "python/", "aiohttp", "httpx", "openai/", "openai-", "anthropic/", "node-fetch", "axios/", "bun", "javascript openai client", "curl/"} {
		generic = generic || strings.HasPrefix(ua, prefix)
	}
	if generic {
		prepared.Header.Set("User-Agent", aisenseUserAgent)
	}
	return prepared, nil
}
