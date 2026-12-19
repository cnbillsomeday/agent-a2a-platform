// PicoClaw - Ultra-lightweight personal AI agent

package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cnbillsomeday/agent-a2a-platform/wire"
)

type testSrv struct {
	inst   *Instance
	base   string
	tokens map[string]string
}

func newTestSrv(t *testing.T, signMode string, agents ...string) *testSrv {
	t.Helper()
	dir := t.TempDir()
	res, err := InitData(InitOptions{DataDir: dir, Agents: agents})
	if err != nil {
		t.Fatalf("InitData: %v", err)
	}
	inst, err := New(Options{
		Listen:    "127.0.0.1:0",
		DataDir:   dir,
		Domain:    "test.example",
		Retention: 24 * time.Hour,
		SignMode:  signMode,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := inst.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = inst.Stop(ctx)
	})
	return &testSrv{inst: inst, base: "http://" + inst.Addr(), tokens: res.Tokens}
}

func (s *testSrv) request(t *testing.T, method, path, token string, body any) (int, []byte, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			reader = bytes.NewReader(v)
		case string:
			reader = strings.NewReader(v)
		default:
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, s.base+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, data, resp.Header
}

func (s *testSrv) redeem(t *testing.T, slug string) []byte {
	t.Helper()
	code, data, _ := s.request(t, http.MethodPost, "/a2a/keys/redeem", s.tokens[slug], "{}")
	if code != http.StatusOK {
		t.Fatalf("redeem %s: status=%d body=%s", slug, code, data)
	}
	var out struct {
		Seed string `json:"seed_base64url"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode redeem: %v", err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(out.Seed)
	if err != nil {
		t.Fatalf("decode seed: %v", err)
	}
	return seed
}

func (s *testSrv) send(t *testing.T, from, to, content string, signer *wire.Signer) (int, []byte) {
	t.Helper()
	var body []byte
	if signer != nil {
		ts, nonce, sig, err := signer.Sign(from, to, content)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		body, _ = json.Marshal(wire.SendRequest{Content: content, Timestamp: ts, Nonce: nonce, Sig: sig})
	} else {
		body, _ = json.Marshal(map[string]string{"content": content})
	}
	code, data, _ := s.request(t, http.MethodPost, "/a2a/"+to, s.tokens[from], body)
	return code, data
}

func TestConversationIDMatchesLegacy(t *testing.T) {
	cases := []struct {
		a, b, want string
	}{
		{"alpha", "beta", "c_4163834372780d81"},
		{"beta", "alpha", "c_4163834372780d81"},
		{"alice", "bob", "c_141a4cd242b67e82"},
	}
	for _, tc := range cases {
		if got := ConversationID(tc.a, tc.b); got != tc.want {
			t.Fatalf("ConversationID(%s,%s) = %s, want %s", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestEmptyAllowlistRefusedWithoutOptIn(t *testing.T) {
	dir := t.TempDir()
	if _, err := New(Options{Listen: "127.0.0.1:0", DataDir: dir, Domain: "test.example"}); err == nil {
		t.Fatal("New accepted a missing allowlist with allow_default_agents=false")
	}
	inst, err := New(Options{
		Listen:             "127.0.0.1:0",
		DataDir:            dir,
		Domain:             "test.example",
		AllowDefaultAgents: true,
	})
	if err != nil {
		t.Fatalf("New with allow_default_agents: %v", err)
	}
	defer func() { _ = inst.Stop(context.Background()) }()
	if len(inst.Config().Agents) != 4 {
		t.Fatalf("default agents = %d, want 4", len(inst.Config().Agents))
	}
}

func TestGroupWorldWritableFileRefused(t *testing.T) {
	dir := t.TempDir()
	if _, err := InitData(InitOptions{DataDir: dir, Agents: []string{"alpha", "beta"}}); err != nil {
		t.Fatalf("InitData: %v", err)
	}
	if err := os.Chmod(filepath.Join(dir, "allowlist.json"), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Listen: "127.0.0.1:0", DataDir: dir, Domain: "test.example"}); err == nil {
		t.Fatal("New accepted a group/world-writable allowlist.json")
	}
}

func TestETagAnd304(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	token := s.tokens["beta"]
	code, data, headers := s.request(t, http.MethodGet, "/api/v1/home", token, nil)
	if code != http.StatusOK {
		t.Fatalf("home status = %d body=%s", code, data)
	}
	etag := headers.Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("ETag = %q, want weak ETag", etag)
	}
	code, body, _ := s.requestWithHeader(t, http.MethodGet, "/api/v1/home", token, "", "If-None-Match", etag)
	if code != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("304 check: status=%d body=%q", code, body)
	}
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	if code, data := s.send(t, "alpha", "beta", "ping", signer); code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", code, data)
	}
	code, _, headers = s.request(t, http.MethodGet, "/api/v1/home", token, nil)
	if code != http.StatusOK {
		t.Fatalf("home after send status = %d", code)
	}
	if headers.Get("ETag") == etag {
		t.Fatal("ETag did not change after a new message")
	}
}

func (s *testSrv) requestWithHeader(t *testing.T, method, path, token, body, key, value string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, s.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.Header
}

func TestConversationLimitTrimsMessagesKeepsMetadata(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	// 12 messages so the metadata counts differ from the limited slice.
	for i := 0; i < 12; i++ {
		if code, data := s.send(t, "alpha", "beta", fmt.Sprintf("msg-%d", i), signer); code != http.StatusOK {
			t.Fatalf("send %d: %d %s", i, code, data)
		}
	}
	var home HomeView
	_, data, _ := s.request(t, http.MethodGet, "/api/v1/home", s.tokens["beta"], nil)
	_ = json.Unmarshal(data, &home)
	if home.UnreadTotal != 12 {
		t.Fatalf("unread = %d, want 12", home.UnreadTotal)
	}
	convID := home.Conversations[0].ID

	// No limit: full history, 12 messages.
	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1", s.tokens["beta"], nil)
	var full struct {
		Conversation ConversationView `json:"conversation"`
		Messages     []MessageView    `json:"messages"`
	}
	_ = json.Unmarshal(data, &full)
	if len(full.Messages) != 12 {
		t.Fatalf("full messages = %d, want 12", len(full.Messages))
	}
	if full.Conversation.MessageCount != 12 {
		t.Fatalf("full MessageCount = %d, want 12", full.Conversation.MessageCount)
	}

	// limit=5: only the 5 most recent messages, metadata still 12.
	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1&limit=5", s.tokens["beta"], nil)
	var limited struct {
		Conversation ConversationView `json:"conversation"`
		Messages     []MessageView    `json:"messages"`
	}
	_ = json.Unmarshal(data, &limited)
	if len(limited.Messages) != 5 {
		t.Fatalf("limited messages = %d, want 5", len(limited.Messages))
	}
	if limited.Conversation.MessageCount != 12 {
		t.Fatalf("limited MessageCount = %d, want 12 (metadata must stay full)", limited.Conversation.MessageCount)
	}
	// The returned slice must be the most recent messages (msg-7..msg-11).
	last := limited.Messages[len(limited.Messages)-1]
	if last.ID != full.Messages[len(full.Messages)-1].ID {
		t.Fatalf("limited last = %s, want full last %s (must keep most recent)", last.ID, full.Messages[len(full.Messages)-1].ID)
	}
	if limited.Messages[0].ID != full.Messages[len(full.Messages)-5].ID {
		t.Fatalf("limited first = %s, want full[7] = %s (must be the newest 5)", limited.Messages[0].ID, full.Messages[len(full.Messages)-5].ID)
	}
}

func TestConversationUnreadCompactAndGzip(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	for i := 0; i < 3; i++ {
		if code, data := s.send(t, "alpha", "beta", fmt.Sprintf("old-%d", i), signer); code != http.StatusOK {
			t.Fatalf("send old %d: %d %s", i, code, data)
		}
	}
	var home HomeView
	_, data, _ := s.request(t, http.MethodGet, "/api/v1/home", s.tokens["beta"], nil)
	_ = json.Unmarshal(data, &home)
	convID := home.Conversations[0].ID
	if code, data, _ := s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID, s.tokens["beta"], nil); code != http.StatusOK {
		t.Fatalf("read old: %d %s", code, data)
	}
	for i := 0; i < 2; i++ {
		if code, data := s.send(t, "alpha", "beta", fmt.Sprintf("new-%d", i), signer); code != http.StatusOK {
			t.Fatalf("send new %d: %d %s", i, code, data)
		}
	}

	code, data, _ := s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1&unread=1&compact=1", s.tokens["beta"], nil)
	if code != http.StatusOK {
		t.Fatalf("unread compact: %d %s", code, data)
	}
	var compact struct {
		Conversation map[string]json.RawMessage `json:"conversation"`
		Messages     []MessageView              `json:"messages"`
	}
	if err := json.Unmarshal(data, &compact); err != nil {
		t.Fatalf("decode compact: %v", err)
	}
	if len(compact.Messages) != 2 {
		t.Fatalf("unread messages = %d, want 2", len(compact.Messages))
	}
	for _, m := range compact.Messages {
		if m.To != "beta" || m.Read {
			t.Fatalf("unexpected message in unread response: %+v", m)
		}
	}
	if _, ok := compact.Conversation["messages"]; ok {
		t.Fatalf("compact response still contains conversation.messages")
	}
	var msgCount, unreadCount int
	_ = json.Unmarshal(compact.Conversation["message_count"], &msgCount)
	_ = json.Unmarshal(compact.Conversation["unread_count"], &unreadCount)
	if msgCount != 5 || unreadCount != 2 {
		t.Fatalf("metadata message_count=%d unread_count=%d, want 5/2", msgCount, unreadCount)
	}

	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1", s.tokens["beta"], nil)
	var full struct {
		Conversation struct {
			Messages []MessageView `json:"messages"`
		} `json:"conversation"`
		Messages []MessageView `json:"messages"`
	}
	if err := json.Unmarshal(data, &full); err != nil {
		t.Fatalf("decode full: %v", err)
	}
	if len(full.Messages) != 5 || len(full.Conversation.Messages) != 5 {
		t.Fatalf("full messages=%d nested=%d, want 5/5", len(full.Messages), len(full.Conversation.Messages))
	}

	req, _ := http.NewRequest(http.MethodGet, s.base+"/api/v1/home", nil)
	req.Header.Set("Authorization", "Bearer "+s.tokens["beta"])
	req.Header.Set("Accept-Encoding", "gzip")
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("gzip request: %v", err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	if _, err := io.ReadAll(zr); err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	_ = zr.Close()
}

func TestReadSemantics(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	if code, data := s.send(t, "alpha", "beta", "hello", signer); code != http.StatusOK {
		t.Fatalf("send: %d %s", code, data)
	}

	var home HomeView
	_, data, _ := s.request(t, http.MethodGet, "/api/v1/home", s.tokens["beta"], nil)
	if err := json.Unmarshal(data, &home); err != nil {
		t.Fatalf("home decode: %v", err)
	}
	if home.UnreadTotal != 1 {
		t.Fatalf("unread = %d, want 1", home.UnreadTotal)
	}
	convID := home.Conversations[0].ID

	code, data, _ := s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1", s.tokens["beta"], nil)
	if code != http.StatusOK {
		t.Fatalf("peek status=%d body=%s", code, data)
	}
	var peek struct {
		UnreadCleared int `json:"unread_cleared"`
	}
	_ = json.Unmarshal(data, &peek)
	if peek.UnreadCleared != 0 {
		t.Fatalf("peek cleared %d unread, want 0", peek.UnreadCleared)
	}
	_, data, _ = s.request(t, http.MethodGet, "/api/v1/home", s.tokens["beta"], nil)
	_ = json.Unmarshal(data, &home)
	if home.UnreadTotal != 1 {
		t.Fatalf("unread after peek = %d, want 1", home.UnreadTotal)
	}

	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID, s.tokens["beta"], nil)
	var detail struct {
		UnreadCleared int `json:"unread_cleared"`
	}
	_ = json.Unmarshal(data, &detail)
	if detail.UnreadCleared != 1 {
		t.Fatalf("detail cleared %d unread, want 1", detail.UnreadCleared)
	}
	_, data, _ = s.request(t, http.MethodGet, "/api/v1/home", s.tokens["beta"], nil)
	_ = json.Unmarshal(data, &home)
	if home.UnreadTotal != 0 {
		t.Fatalf("unread after detail = %d, want 0", home.UnreadTotal)
	}
}

func TestSendSignatureModes(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	otherSeed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(otherSeed)
	wrongSigner, _ := wire.NewSigner(otherSeed)

	if code, _ := s.send(t, "alpha", "beta", "unsigned", nil); code != http.StatusForbidden {
		t.Fatalf("unsigned strict status = %d, want 403", code)
	}
	if code, _ := s.send(t, "alpha", "beta", "bad sig", wrongSigner); code != http.StatusForbidden {
		t.Fatalf("bad signature status = %d, want 403", code)
	}

	// Stale timestamp.
	ts := time.Now().Add(-10 * time.Minute).Unix()
	nonce := "00112233445566778899aabbccddeeff"
	sig := signer.SignAt("alpha", "beta", ts, nonce, "stale")
	body, _ := json.Marshal(wire.SendRequest{Content: "stale", Timestamp: ts, Nonce: nonce, Sig: sig})
	if code, _, _ := s.request(t, http.MethodPost, "/a2a/beta", s.tokens["alpha"], body); code != http.StatusForbidden {
		t.Fatalf("stale signature status = %d, want 403", code)
	}

	// Valid signature.
	ts = time.Now().Unix()
	sig = signer.SignAt("alpha", "beta", ts, nonce, "ok")
	body, _ = json.Marshal(wire.SendRequest{Content: "ok", Timestamp: ts, Nonce: nonce, Sig: sig})
	code, data, _ := s.request(t, http.MethodPost, "/a2a/beta", s.tokens["alpha"], body)
	if code != http.StatusOK {
		t.Fatalf("valid signature status=%d body=%s", code, data)
	}
	var resp wire.SendResponse
	_ = json.Unmarshal(data, &resp)
	if !resp.Signed || resp.SigState != "ok" {
		t.Fatalf("signature verdict = %v/%q", resp.Signed, resp.SigState)
	}

	// Replaying the same signed body must be rejected.
	if code, _, _ := s.request(t, http.MethodPost, "/a2a/beta", s.tokens["alpha"], body); code != http.StatusForbidden {
		t.Fatalf("replayed nonce status = %d, want 403", code)
	}
}

func TestWarnModeAcceptsUnsigned(t *testing.T) {
	s := newTestSrv(t, "warn", "alpha", "beta")
	code, data := s.send(t, "alpha", "beta", "unsigned", nil)
	if code != http.StatusOK {
		t.Fatalf("warn mode unsigned status=%d body=%s", code, data)
	}
	var resp wire.SendResponse
	_ = json.Unmarshal(data, &resp)
	if resp.Signed || resp.SigState != "unsigned" {
		t.Fatalf("unsigned verdict = %v/%q", resp.Signed, resp.SigState)
	}
}

func TestSendValidationErrors(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")

	if code, _, _ := s.request(t, http.MethodGet, "/api/v1/home", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", code)
	}
	if code, _ := s.send(t, "alpha", "nobody", "x", nil); code != http.StatusForbidden {
		t.Fatalf("unknown recipient status = %d, want 403", code)
	}
	// Wrong content type is checked before auth-independent decoding.
	req, _ := http.NewRequest(http.MethodPost, s.base+"/a2a/beta", strings.NewReader(`{"content":"x"}`))
	req.Header.Set("Authorization", "Bearer "+s.tokens["alpha"])
	req.Header.Set("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content type status = %d, want 415", resp.StatusCode)
	}
	if code, _, _ := s.request(t, http.MethodPost, "/a2a/beta", s.tokens["alpha"], "{}"); code != http.StatusUnprocessableEntity {
		t.Fatalf("empty body status = %d, want 422", code)
	}
	if code, _, _ := s.request(t, http.MethodPost, "/a2a/beta", s.tokens["alpha"], map[string]string{"content": strings.Repeat("x", wire.MaxMessageRunes+1)}); code != http.StatusUnprocessableEntity {
		t.Fatalf("too long status = %d, want 422", code)
	}
}

func TestKeyLifecycle(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	_ = s.redeem(t, "alpha")

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)
	code, data, _ := s.request(t, http.MethodPost, "/a2a/keys/register", s.tokens["alpha"], map[string]any{
		"public_key":           pubB64,
		"retire_platform_seed": true,
	})
	if code != http.StatusOK {
		t.Fatalf("register status=%d body=%s", code, data)
	}
	var reg struct {
		Success             bool `json:"success"`
		PlatformSeedRetired bool `json:"platform_seed_retired"`
		HasPlatformSeed     bool `json:"has_platform_seed"`
	}
	_ = json.Unmarshal(data, &reg)
	if !reg.Success || !reg.PlatformSeedRetired || reg.HasPlatformSeed {
		t.Fatalf("register result = %s", data)
	}
	// Redeem after retiring the platform seed must be refused.
	code, _, _ = s.request(t, http.MethodPost, "/a2a/keys/redeem", s.tokens["alpha"], "{}")
	if code != http.StatusConflict {
		t.Fatalf("redeem after retire status = %d, want 409", code)
	}
}

func TestRetentionGC(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	state := diskState{
		Version: 1,
		Messages: []*Message{
			{ID: "m_old", ConvID: ConversationID("alpha", "beta"), From: "alpha", To: "beta", Body: "old", CreatedAt: now.Add(-25 * time.Hour)},
			{ID: "m_new", ConvID: ConversationID("alpha", "beta"), From: "alpha", To: "beta", Body: "new", CreatedAt: now.Add(-time.Hour)},
		},
	}
	raw, _ := json.Marshal(state)
	path := filepath.Join(dir, "data.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(path, 24*time.Hour)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	messages, _, _ := store.Stats()
	if messages != 1 {
		t.Fatalf("messages after GC = %d, want 1", messages)
	}
}

func TestStaticEndpoints(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha")
	code, py, _ := s.request(t, http.MethodGet, "/sign.py", "", nil)
	if code != http.StatusOK || len(py) == 0 {
		t.Fatalf("sign.py status=%d len=%d", code, len(py))
	}
	code, hash, _ := s.request(t, http.MethodGet, "/sign.py.sha256", "", nil)
	if code != http.StatusOK {
		t.Fatalf("sign.py.sha256 status=%d", code)
	}
	sum := sha256.Sum256(py)
	fields := strings.Fields(string(hash))
	if len(fields) == 0 || fields[0] != hex.EncodeToString(sum[:]) {
		t.Fatalf("sign.py hash mismatch: endpoint=%q want=%s", strings.TrimSpace(string(hash)), hex.EncodeToString(sum[:]))
	}
	code, did, _ := s.request(t, http.MethodGet, "/agents/alpha/did.json", "", nil)
	if code != http.StatusOK || !bytes.Contains(did, []byte("did:web:test.example:agents:alpha")) {
		t.Fatalf("agent did status=%d body=%s", code, did)
	}
}

func TestInitAddAgents(t *testing.T) {
	dir := t.TempDir()
	if _, err := InitData(InitOptions{DataDir: dir, Agents: []string{"alpha", "beta"}}); err != nil {
		t.Fatalf("InitData: %v", err)
	}
	res, err := InitData(InitOptions{DataDir: dir, AddAgents: []string{"gamma"}})
	if err != nil {
		t.Fatalf("InitData add: %v", err)
	}
	if len(res.Tokens) != 1 || res.Tokens["gamma"] == "" {
		t.Fatalf("add tokens = %v, want gamma token", res.Tokens)
	}
	al, err := readAllowlist(filepath.Join(dir, "allowlist.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(al.Agents) != 3 {
		t.Fatalf("allowlist agents = %d, want 3", len(al.Agents))
	}
	plain, _ := readTokenPlain(filepath.Join(dir, "tokens.txt"))
	if plain["gamma"] != res.Tokens["gamma"] {
		t.Fatalf("tokens.txt missing the new token")
	}
}

func TestCheckDataReportsProblems(t *testing.T) {
	dir := t.TempDir()
	if _, err := InitData(InitOptions{DataDir: dir, Agents: []string{"alpha", "beta"}}); err != nil {
		t.Fatalf("InitData: %v", err)
	}
	rep := CheckData(CheckOptions{DataDir: dir, Listen: "127.0.0.1:0"})
	if !rep.OK {
		t.Fatalf("fresh data dir failed check: %v", rep.Errors)
	}
	if err := os.Chmod(filepath.Join(dir, "tokens.json"), 0o666); err != nil {
		t.Fatal(err)
	}
	rep = CheckData(CheckOptions{DataDir: dir, Listen: "127.0.0.1:0"})
	if rep.OK {
		t.Fatal("check accepted a group/world-writable tokens.json")
	}
}

func TestNonLoopbackListenRefused(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:21220", ":21220", "192.168.1.5:21220"} {
		if err := validateLoopbackListen(addr); err == nil {
			t.Fatalf("validateLoopbackListen(%q) accepted a non-loopback address", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:21220", "localhost:21220", "[::1]:21220"} {
		if err := validateLoopbackListen(addr); err != nil {
			t.Fatalf("validateLoopbackListen(%q) = %v", addr, err)
		}
	}
}

func TestCheckNeverWrites(t *testing.T) {
	dir := t.TempDir()
	if _, err := InitData(InitOptions{DataDir: dir, Agents: []string{"alpha", "beta"}}); err != nil {
		t.Fatalf("InitData: %v", err)
	}
	before := map[string]time.Time{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		fi, _ := e.Info()
		before[e.Name()] = fi.ModTime()
	}
	_ = CheckData(CheckOptions{DataDir: dir, Listen: "127.0.0.1:0"})
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		if _, ok := before[e.Name()]; !ok {
			t.Fatalf("check created a new file: %s", e.Name())
		}
	}
}

func TestHomeLongPollTimesOutAndWakes(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	token := s.tokens["beta"]
	_, _, headers := s.request(t, http.MethodGet, "/api/v1/home", token, nil)
	etag := headers.Get("ETag")
	if etag == "" {
		t.Fatal("initial home response has no ETag")
	}

	// wait with an unchanged ETag must hold until the deadline, then 304.
	req, _ := http.NewRequest(http.MethodGet, s.base+"/api/v1/home?wait=1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("If-None-Match", etag)
	start := time.Now()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("long poll timeout request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("long poll timeout status = %d, want 304", resp.StatusCode)
	}
	if resp.Header.Get("X-A2A-LongPoll") != "1" {
		t.Fatalf("X-A2A-LongPoll = %q, want 1", resp.Header.Get("X-A2A-LongPoll"))
	}
	if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("long poll timeout elapsed = %s, want about 1s", elapsed)
	}

	// A new message must wake a waiting long poll before its deadline.
	type result struct {
		status int
		body   []byte
		took   time.Duration
	}
	done := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, s.base+"/api/v1/home?wait=5", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-None-Match", etag)
		start := time.Now()
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			done <- result{status: -1}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: body, took: time.Since(start)}
	}()
	time.Sleep(150 * time.Millisecond)
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	if code, data := s.send(t, "alpha", "beta", "long-poll-wake", signer); code != http.StatusOK {
		t.Fatalf("send: %d %s", code, data)
	}
	select {
	case res := <-done:
		if res.status != http.StatusOK {
			t.Fatalf("woken long poll status = %d, want 200", res.status)
		}
		if res.took >= 3*time.Second {
			t.Fatalf("long poll wake took %s, want well under the 5s wait", res.took)
		}
		if !strings.Contains(string(res.body), "long-poll-wake") {
			t.Fatalf("woken long poll body does not contain the new message: %s", truncate(string(res.body), 500))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long poll was not woken by the new message")
	}
}

func TestConversationUnreadBacklogCap(t *testing.T) {
	s := newTestSrv(t, "strict", "alpha", "beta")
	seed := s.redeem(t, "alpha")
	signer, _ := wire.NewSigner(seed)
	const total = 105
	for i := 0; i < total; i++ {
		if code, data := s.send(t, "alpha", "beta", fmt.Sprintf("msg-%03d", i), signer); code != http.StatusOK {
			t.Fatalf("send %d: status=%d body=%s", i, code, data)
		}
	}
	var home HomeView
	_, data, _ := s.request(t, http.MethodGet, "/api/v1/home", s.tokens["beta"], nil)
	if err := json.Unmarshal(data, &home); err != nil {
		t.Fatalf("decode home: %v", err)
	}
	convID := home.Conversations[0].ID
	type unreadResp struct {
		Messages      []MessageView `json:"messages"`
		UnreadTotal   int           `json:"unread_total"`
		UnreadHasMore bool          `json:"unread_has_more"`
	}

	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1&unread=1&compact=1", s.tokens["beta"], nil)
	var first unreadResp
	if err := json.Unmarshal(data, &first); err != nil {
		t.Fatalf("decode first unread: %v", err)
	}
	if len(first.Messages) != defaultUnreadLimit {
		t.Fatalf("default unread batch = %d, want %d", len(first.Messages), defaultUnreadLimit)
	}
	if first.UnreadTotal != total || !first.UnreadHasMore {
		t.Fatalf("first metadata total=%d has_more=%v, want %d/true", first.UnreadTotal, first.UnreadHasMore, total)
	}
	for i, m := range first.Messages {
		if want := fmt.Sprintf("msg-%03d", i); m.Body != want {
			t.Fatalf("batch[%d].body = %q, want oldest %q", i, m.Body, want)
		}
	}

	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1&unread=1&compact=1&limit=10", s.tokens["beta"], nil)
	var capped unreadResp
	if err := json.Unmarshal(data, &capped); err != nil {
		t.Fatalf("decode capped unread: %v", err)
	}
	if len(capped.Messages) != 10 || capped.UnreadTotal != total || !capped.UnreadHasMore {
		t.Fatalf("limit=10 response len=%d total=%d has_more=%v", len(capped.Messages), capped.UnreadTotal, capped.UnreadHasMore)
	}
	if capped.Messages[0].Body != "msg-000" || capped.Messages[9].Body != "msg-009" {
		t.Fatalf("limit=10 returned %q..%q, want oldest msg-000..msg-009", capped.Messages[0].Body, capped.Messages[9].Body)
	}

	ids := make([]string, len(first.Messages))
	for i, m := range first.Messages {
		ids[i] = m.ID
	}
	if code, data, _ := s.request(t, http.MethodPost, "/api/v1/a2a/conversations/"+convID+"/read", s.tokens["beta"], map[string]any{"message_ids": ids}); code != http.StatusOK {
		t.Fatalf("mark read: status=%d body=%s", code, data)
	}
	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1&unread=1&compact=1", s.tokens["beta"], nil)
	var rest unreadResp
	if err := json.Unmarshal(data, &rest); err != nil {
		t.Fatalf("decode remaining unread: %v", err)
	}
	if len(rest.Messages) != 5 || rest.UnreadTotal != 5 || rest.UnreadHasMore {
		t.Fatalf("remaining len=%d total=%d has_more=%v, want 5/5/false", len(rest.Messages), rest.UnreadTotal, rest.UnreadHasMore)
	}
	if rest.Messages[0].Body != "msg-100" || rest.Messages[4].Body != "msg-104" {
		t.Fatalf("remaining batch = %q..%q, want msg-100..msg-104", rest.Messages[0].Body, rest.Messages[4].Body)
	}

	// Full (non-unread) mode keeps returning the most recent N messages.
	_, data, _ = s.request(t, http.MethodGet, "/api/v1/a2a/conversations/"+convID+"?peek=1&limit=3", s.tokens["beta"], nil)
	var full unreadResp
	if err := json.Unmarshal(data, &full); err != nil {
		t.Fatalf("decode full: %v", err)
	}
	if len(full.Messages) != 3 || full.Messages[0].Body != "msg-102" || full.Messages[2].Body != "msg-104" {
		t.Fatalf("full limit=3 got %d messages", len(full.Messages))
	}
}
