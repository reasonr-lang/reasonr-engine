package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/push"
)

const pushModel = `role push

external(push) Push
  request send(token string, title string, body string, link string)

actor Rider
  id uuid
  device string?

  @create
  @mcp(hidden)
  command(self) Register(token string)
    registered(token: token)

  @mcp(hidden)
  command(self) Arrive()
    if device != none
      Push.send(token: device, title: "Your driver is here", body: "Maria, a white Camry", link: "/ui/Rider/Home")
    arrived()

  event registered(token string)
    device = token

  event arrived()
`

// TestPushIntegration: an external system of the push type delivers the
// request to the browser's subscription by Web Push (compiler plan 0053,
// U4): the push service gets it encrypted for the subscription, with the
// engine's VAPID key.
func TestPushIntegration(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.rr"), []byte(pushModel), 0o644); err != nil {
		t.Fatal(err)
	}
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	secret := make([]byte, 16)
	_, _ = rand.Read(secret)
	var mu sync.Mutex
	var got []byte
	var auth string
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got, _ = io.ReadAll(r.Body)
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusCreated)
	}))
	defer svc.Close()
	priv, pub, err := push.NewVAPID()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_VAPID", priv)
	cfg := filepath.Join(t.TempDir(), "engine.yaml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`
stores:
  main: { type: memory }
state: main
integrations:
  retry: { initial: 50ms, multiplier: 2, max_interval: 1s, max_elapsed: 10s }
  Push: { type: push, vapid: { private_env: TEST_VAPID, subject: "mailto:ops@fareline.test" } }
ingress:
  - { type: http, listen: "127.0.0.1:0", ui: { push_key: %q } }
`, pub)), 0o644); err != nil {
		t.Fatal(err)
	}
	base, stop := server(t, "--config", cfg, "--model", dir, "--test")
	defer stop()
	const r1 = "00000000-0000-4000-8000-0000000000c1"
	rider := "Test actor=Rider:" + r1
	sub, _ := json.Marshal(map[string]any{"endpoint": svc.URL + "/wpush/abc", "keys": map[string]string{
		"p256dh": base64.RawURLEncoding.EncodeToString(ua.PublicKey().Bytes()), "auth": base64.RawURLEncoding.EncodeToString(secret)}})
	body, _ := json.Marshal(map[string]string{"token": string(sub)})
	if code, out := call(t, base, "POST", "/api/Rider/"+r1+"/Register", rider, string(body)); code != 200 {
		t.Fatalf("register: %d %s", code, out)
	}
	if code, out := call(t, base, "POST", "/api/Rider/"+r1+"/Arrive", rider, `{}`); code != 200 {
		t.Fatalf("arrive: %d %s", code, out)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the push service got nothing")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var m push.Message
	if err := json.Unmarshal(decrypt(t, got, ua, secret), &m); err != nil || m.Title != "Your driver is here" || m.Link != "/ui/Rider/Home" {
		t.Errorf("the notification: %+v %v", m, err)
	}
	if !strings.Contains(auth, "k="+pub) {
		t.Errorf("the VAPID key: %s", auth)
	}
}

func decrypt(t *testing.T, body []byte, ua *ecdh.PrivateKey, secret []byte) []byte {
	t.Helper()
	salt, idlen := body[:16], int(body[20])
	asPub, rec := body[21:21+idlen], body[21+idlen:]
	asKey, err := ecdh.P256().NewPublicKey(asPub)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := ua.ECDH(asKey)
	info := append(append([]byte("WebPush: info\x00"), ua.PublicKey().Bytes()...), asPub...)
	ikm, _ := hkdf.Key(sha256.New, shared, secret, string(info), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	return plain[:len(plain)-1]
}
