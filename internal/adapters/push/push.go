// Package push sends an external system's request as a push notification
// (compiler plan 0053, U4): to a browser's subscription by Web Push — RFC
// 8030 with VAPID (RFC 8292) and the aes128gcm encryption of RFC 8291 —
// and to a phone's Expo token by Expo's push service. The request's
// parameters name the token, the title, the text and the place in the app
// the notification opens.
package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/reasonr-lang/reasonr-engine/internal/adapters/http/integration"
	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/ports"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// DefaultExpo is Expo's push service.
const DefaultExpo = "https://exp.host/--/api/v2/push/send"

// Transport delivers a request as a push notification.
type Transport struct {
	Catalog kind.Catalog
	// VAPID signs Web Push; nil — a browser's subscription is refused.
	VAPID *VAPID
	// Expo is the address of Expo's push service; "" — DefaultExpo.
	Expo   string
	Client *http.Client
	// Fields name the request's parameters: token, title, body, link;
	// by default those names, text for body and url for link too.
	Fields map[string]string
	// TTL is how long a push service keeps an undelivered notification.
	TTL time.Duration
}

var _ ports.Transport = (*Transport)(nil)

// VAPID is the application server's key pair (RFC 8292) and its contact.
type VAPID struct {
	Key     *ecdsa.PrivateKey
	Subject string // mailto: or https:
}

// Message is what a notification carries: the service worker shows it.
type Message struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Link  string `json:"link,omitempty"`
}

// Send delivers a request: the token decides the way.
func (t *Transport) Send(ctx context.Context, lr *kind.LeasedRequest) error {
	s, err := t.Catalog.Schema(lr.Tenant)
	if err != nil {
		return err
	}
	req := &lr.Request
	ti := s.Type(req.System)
	if ti == nil || int(req.Request) >= len(ti.Methods) {
		return fmt.Errorf("%w: unknown request %d.%d", port.ErrPermanent, req.System, req.Request)
	}
	mi := &ti.Methods[req.Request]
	body, err := integration.Body(s, lr.Arena, mi, req.Args, nil)
	if err != nil {
		return fmt.Errorf("%w: arguments of %s.%s: %v", port.ErrPermanent, ti.Name, mi.Name, err)
	}
	var args map[string]any
	if err := json.Unmarshal(body, &args); err != nil {
		return fmt.Errorf("%w: %v", port.ErrPermanent, err)
	}
	field := func(name string, alts ...string) string {
		for _, k := range append([]string{t.Fields[name], name}, alts...) {
			if v, ok := args[k].(string); ok && k != "" {
				return v
			}
		}
		return ""
	}
	token := field("token")
	msg := Message{Title: field("title"), Body: field("body", "text"), Link: field("link", "url")}
	switch {
	case strings.HasPrefix(token, "{"):
		return t.webPush(ctx, token, msg, integration.Key(lr.Arena, req.Key))
	case strings.HasPrefix(token, "ExponentPushToken[") || strings.HasPrefix(token, "ExpoPushToken["):
		return t.expo(ctx, token, msg)
	case token == "":
		return fmt.Errorf("%w: %s.%s: no token", port.ErrPermanent, ti.Name, mi.Name)
	}
	return fmt.Errorf("%w: %s.%s: %.24q… is neither a browser's push subscription nor an Expo token", port.ErrPermanent, ti.Name, mi.Name, token)
}

// Subscription is a browser's push subscription (PushSubscription.toJSON).
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func (t *Transport) client() *http.Client {
	if t.Client != nil {
		return t.Client
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// webPush sends a notification to a browser's push service: 201 is
// delivered; 404 and 410 — the subscription is gone, for good.
func (t *Transport) webPush(ctx context.Context, token string, msg Message, topic string) error {
	if t.VAPID == nil {
		return fmt.Errorf("%w: a browser's subscription, but integrations: push has no vapid key", port.ErrPermanent)
	}
	var sub Subscription
	if err := json.Unmarshal([]byte(token), &sub); err != nil || sub.Endpoint == "" {
		return fmt.Errorf("%w: not a push subscription: %v", port.ErrPermanent, err)
	}
	ua, err := b64(sub.Keys.P256dh)
	if err != nil {
		return fmt.Errorf("%w: keys.p256dh: %v", port.ErrPermanent, err)
	}
	secret, err := b64(sub.Keys.Auth)
	if err != nil {
		return fmt.Errorf("%w: keys.auth: %v", port.ErrPermanent, err)
	}
	payload, _ := json.Marshal(msg)
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	body, err := Encrypt(payload, ua, secret, as, salt)
	if err != nil {
		return fmt.Errorf("%w: %v", port.ErrPermanent, err)
	}
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		return fmt.Errorf("%w: endpoint: %v", port.ErrPermanent, err)
	}
	jwt, err := t.VAPID.token(u.Scheme+"://"+u.Host, time.Now())
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %v", port.ErrPermanent, err)
	}
	ttl := t.TTL
	if ttl == 0 {
		ttl = 24 * time.Hour
	}
	r.Header.Set("TTL", fmt.Sprint(int(ttl.Seconds())))
	r.Header.Set("Content-Encoding", "aes128gcm")
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("Urgency", "high")
	r.Header.Set("Authorization", "vapid t="+jwt+", k="+t.VAPID.Public())
	resp, err := t.client().Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode/100 == 2:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return fmt.Errorf("%w: the push subscription is gone: HTTP %d", port.ErrPermanent, resp.StatusCode)
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w: the push service refused: HTTP %d %s", port.ErrPermanent, resp.StatusCode, bytes.TrimSpace(text))
	}
	return fmt.Errorf("the push service: HTTP %d %s", resp.StatusCode, bytes.TrimSpace(text))
}

// expo sends a notification through Expo's push service to a phone.
func (t *Transport) expo(ctx context.Context, token string, msg Message) error {
	body, _ := json.Marshal(map[string]any{"to": token, "title": msg.Title, "body": msg.Body, "data": map[string]string{"link": msg.Link}, "sound": "default"})
	target := t.Expo
	if target == "" {
		target = DefaultExpo
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %v", port.ErrPermanent, err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	resp, err := t.client().Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Data struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			Details struct {
				Error string `json:"error"`
			} `json:"details"`
		} `json:"data"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("push: Expo's service: HTTP %d %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	_ = json.Unmarshal(raw, &out)
	switch {
	case out.Data.Status == "ok":
		return nil
	case out.Data.Details.Error == "DeviceNotRegistered" || out.Data.Details.Error == "InvalidCredentials" || out.Data.Details.Error == "MessageTooBig":
		return fmt.Errorf("%w: Expo: %s: %s", port.ErrPermanent, out.Data.Details.Error, out.Data.Message)
	}
	return fmt.Errorf("push: Expo: %s %s", out.Data.Details.Error, out.Data.Message)
}

// Encrypt is RFC 8291's aes128gcm content coding of a payload for a
// subscription's key ua (65 bytes, uncompressed) and authentication
// secret, with the application server's ephemeral key as and a salt: the
// header (salt, record size, the key) and one record.
func Encrypt(payload, ua, secret []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	uaKey, err := ecdh.P256().NewPublicKey(ua)
	if err != nil {
		return nil, fmt.Errorf("the subscription's key: %w", err)
	}
	shared, err := as.ECDH(uaKey)
	if err != nil {
		return nil, err
	}
	asPub := as.PublicKey().Bytes()
	info := append(append([]byte("WebPush: info\x00"), ua...), asPub...)
	ikm, err := hkdf.Key(sha256.New, shared, secret, string(info), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	const rs = 4096
	if len(payload)+1+16 > rs {
		return nil, errors.New("the payload is larger than one record")
	}
	out := make([]byte, 0, 16+4+1+len(asPub)+len(payload)+17)
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, rs)
	out = append(out, byte(len(asPub)))
	out = append(out, asPub...)
	return gcm.Seal(out, nonce, append(append([]byte{}, payload...), 2), nil), nil
}

// ParseVAPID reads a key pair: the private scalar in base64url (as
// reasonrd push keys prints it).
func ParseVAPID(private, subject string) (*VAPID, error) {
	d, err := b64(private)
	if err != nil || len(d) != 32 {
		return nil, fmt.Errorf("vapid: the private key is 32 bytes in base64url")
	}
	k, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
	if err != nil {
		return nil, fmt.Errorf("vapid: %w", err)
	}
	if !strings.HasPrefix(subject, "mailto:") && !strings.HasPrefix(subject, "https:") {
		return nil, fmt.Errorf("vapid: subject is a mailto: or https: contact")
	}
	return &VAPID{Key: k, Subject: subject}, nil
}

// NewVAPID makes a key pair: its private and public keys in base64url.
func NewVAPID() (private, public string, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	v := &VAPID{Key: k}
	raw, err := k.Bytes()
	if err != nil {
		return "", "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), v.Public(), nil
}

// Public is the key the browsers subscribe with (applicationServerKey).
func (v *VAPID) Public() string {
	pub, _ := v.Key.PublicKey.Bytes()
	return base64.RawURLEncoding.EncodeToString(pub)
}

// token is the VAPID JWT for a push service's origin (ES256).
func (v *VAPID) token(aud string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	head := enc.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, _ := json.Marshal(map[string]any{"aud": aud, "exp": now.Add(12 * time.Hour).Unix(), "sub": v.Subject})
	signing := head + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, v.Key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig), nil
}

// verify checks a VAPID JWT's signature: for the tests.
func verify(pub *ecdsa.PublicKey, jwt string) bool {
	i := strings.LastIndexByte(jwt, '.')
	sig, err := base64.RawURLEncoding.DecodeString(jwt[i+1:])
	if err != nil || len(sig) != 64 {
		return false
	}
	sum := sha256.Sum256([]byte(jwt[:i]))
	return ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}

func b64(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
