package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

func dec(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestEncryptRFC8291: the example of RFC 8291, §5, byte for byte.
func TestEncryptRFC8291(t *testing.T) {
	as, err := ecdh.P256().NewPrivateKey(dec(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Encrypt([]byte("When I grow up, I want to be a watermelon"),
		dec(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"),
		dec(t, "BTBZMqHH6r4Tts7J_aSIgg"), as, dec(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if s := base64.RawURLEncoding.EncodeToString(got); s != want {
		t.Errorf("got  %s\nwant %s", s, want)
	}
}

// Decrypt is the browser's side of RFC 8291: for the tests.
func Decrypt(t *testing.T, body []byte, ua *ecdh.PrivateKey, secret []byte) []byte {
	t.Helper()
	salt, idlen := body[:16], int(body[20])
	if rs := binary.BigEndian.Uint32(body[16:20]); rs != 4096 {
		t.Fatalf("record size %d", rs)
	}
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
	if plain[len(plain)-1] != 2 {
		t.Fatalf("no last record's delimiter")
	}
	return plain[:len(plain)-1]
}

func TestVAPID(t *testing.T) {
	priv, pub, err := NewVAPID()
	if err != nil {
		t.Fatal(err)
	}
	v, err := ParseVAPID(priv, "mailto:ops@fareline.test")
	if err != nil || v.Public() != pub || len(dec(t, pub)) != 65 {
		t.Fatalf("%v %s %s", err, v.Public(), pub)
	}
	jwt, err := v.token("https://push.example", time.Now())
	if err != nil || !verify(&v.Key.PublicKey, jwt) {
		t.Fatalf("the JWT: %v", err)
	}
	if _, err := ParseVAPID(priv, "ops"); err == nil {
		t.Error("a subject without mailto:")
	}
	_ = rand.Reader
}

// TestWebPushAndExpo: a browser's subscription gets the notification
// encrypted for it, with the VAPID JWT; a gone one fails for good; a
// phone's Expo token goes through Expo's service.
func TestWebPushAndExpo(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	secret := make([]byte, 16)
	_, _ = rand.Read(secret)
	priv, _, _ := NewVAPID()
	v, _ := ParseVAPID(priv, "mailto:ops@fareline.test")
	var got []byte
	var auth, enc string
	status := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		auth, enc = r.Header.Get("Authorization"), r.Header.Get("Content-Encoding")
		if r.URL.Path == "/expo" {
			var m map[string]any
			_ = json.Unmarshal(got, &m)
			if m["to"] == "ExponentPushToken[gone]" {
				_, _ = w.Write([]byte(`{"data":{"status":"error","message":"not registered","details":{"error":"DeviceNotRegistered"}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"status":"ok","id":"x"}}`))
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	tr := &Transport{VAPID: v, Expo: srv.URL + "/expo"}
	sub, _ := json.Marshal(map[string]any{"endpoint": srv.URL + "/push/abc", "keys": map[string]string{
		"p256dh": base64.RawURLEncoding.EncodeToString(ua.PublicKey().Bytes()), "auth": base64.RawURLEncoding.EncodeToString(secret)}})
	msg := Message{Title: "Your driver is here", Body: "Maria, a white Camry", Link: "/ui/Rider/RiderHome"}
	if err := tr.webPush(context.Background(), string(sub), msg, "k"); err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(Decrypt(t, got, ua, secret), &back); err != nil || back != msg {
		t.Errorf("decrypted %+v %v", back, err)
	}
	if enc != "aes128gcm" || !strings.HasPrefix(auth, "vapid t=") || !strings.Contains(auth, ", k="+v.Public()) ||
		!verify(&v.Key.PublicKey, strings.TrimPrefix(strings.Split(auth, ",")[0], "vapid t=")) {
		t.Errorf("headers: %s %s", enc, auth)
	}
	status = http.StatusGone
	if err := tr.webPush(context.Background(), string(sub), msg, "k"); !errors.Is(err, port.ErrPermanent) {
		t.Errorf("a gone subscription: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := tr.webPush(context.Background(), string(sub), msg, "k"); err == nil || errors.Is(err, port.ErrPermanent) {
		t.Errorf("a push service down is retried: %v", err)
	}
	if err := tr.expo(context.Background(), "ExponentPushToken[abc]", msg); err != nil {
		t.Errorf("expo: %v", err)
	}
	var m map[string]any
	_ = json.Unmarshal(got, &m)
	if m["to"] != "ExponentPushToken[abc]" || m["title"] != msg.Title || m["data"].(map[string]any)["link"] != msg.Link {
		t.Errorf("expo's body: %s", got)
	}
	if err := tr.expo(context.Background(), "ExponentPushToken[gone]", msg); !errors.Is(err, port.ErrPermanent) {
		t.Errorf("a phone not registered: %v", err)
	}
	if err := (&Transport{}).webPush(context.Background(), string(sub), msg, "k"); !errors.Is(err, port.ErrPermanent) {
		t.Errorf("no vapid key: %v", err)
	}
}
