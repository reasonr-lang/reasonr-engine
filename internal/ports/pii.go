package ports

import (
	"context"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// KeyCache is a store with a cache of personal data keys: it drops from
// the cache the keys of subjects forgotten by another engine instance
// (RFC §20).
type KeyCache interface {
	DropKeys(tenant port.Tenant, subjects []port.SubjectRef)
}

// ForgetHub broadcasts forgotten subjects between engine instances (RFC
// §20); the notification hub that connects them does it. Without it, an
// instance would decrypt the outbox and responses by key with the old key
// until the cache expires. The stores are correct without it.
type ForgetHub interface {
	// PublishForgotten tells the instances about subjects forgotten by a commit.
	PublishForgotten(ctx context.Context, tenant port.Tenant, subjects []port.SubjectRef) error
	// OnForgotten subscribes fn to these messages, its own included.
	OnForgotten(fn func(tenant port.Tenant, subjects []port.SubjectRef))
}

// PIIRecognizer finds personal data in free text (compiler plan 0054): a
// service inside the deployment's perimeter — Presidio's analyzer — so
// no text leaves it to be scanned. kinds are the policy's (phone, email,
// card, iban, person, location, document, ip); a recognizer maps them to
// its own.
type PIIRecognizer interface {
	Analyze(ctx context.Context, text, lang string, kinds []string) ([]PIIFinding, error)
}

// PIIFinding is personal data in a text: its kind, its byte offsets,
// the recognizer's confidence from 0 to 1.
type PIIFinding struct {
	Kind       string
	Start, End int
	Score      float64
}
