package pii

import (
	"context"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/reasonr-lang/reasonr-engine/port"
)

// Personal values cross to the framework's other processes over the bus
// (compiler plan 0050, contexts in other processes) as their ciphertexts
// with an envelope: the subject keys that sealed them, each wrapped by the
// tenant's transport key, and that key wrapped by the KMS master key. Every
// process of a deployment shares the KMS, not the stores that keep the
// subject keys; an outsider without the KMS reads neither. A process opens
// the values with the envelope's keys only (Keyring.Unsealer): the copy it
// keeps is its model's, sealed under its own keys where its fields are
// sensitive. What the bus retains stays readable to a holder of the KMS
// for the bus's retention.

// TransportKeyContext is the KMS context of a tenant's transport key.
func TransportKeyContext(tenant port.Tenant) string { return "reasonr/transport/" + string(tenant) }

// Envelope is the keys of some ciphertexts, for another process.
type Envelope struct {
	// Transport is the tenant's transport key wrapped by the KMS.
	Transport []byte        `json:"transport"`
	Keys      []EnvelopeKey `json:"keys"`
}

// EnvelopeKey is a subject key of a version wrapped by the transport key.
type EnvelopeKey struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Version uint32 `json:"version"`
	Wrapped []byte `json:"wrapped"`
}

// transport is a tenant's transport key of this process.
type transport struct {
	wrapped []byte
	aead    cipher.AEAD
	expires time.Time
}

// transports are a keyring's transport keys: its own by tenant (it seals
// with them), the others' by their wrapped bytes (it opens with them).
type transports struct {
	mu     sync.Mutex
	own    map[port.Tenant]*transport
	opened map[string]cipher.AEAD
}

// Envelope returns the envelope of the subject keys of versions keys, for
// another process; a key no longer live at its version (forgotten, or
// replaced) is left out, and the values it sealed read none there.
func (k *Keyring) Envelope(ctx context.Context, tenant port.Tenant, keys []port.KeyVersion) (*Envelope, error) {
	tk, err := k.transportKey(ctx, tenant)
	if err != nil {
		return nil, err
	}
	s := k.Sealer(tenant)
	t, err := s.tenantKeys(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]port.SubjectRef, len(keys))
	for i, kv := range keys {
		refs[i] = kv.Subject
	}
	stored, err := k.keys.SubjectKeys(ctx, tenant, refs)
	if err != nil {
		return nil, err
	}
	env := &Envelope{Transport: tk.wrapped}
	for _, kv := range keys {
		for _, wk := range stored {
			if wk.Subject != kv.Subject || wk.Version != kv.Version || wk.Wrapped == nil {
				continue
			}
			raw, err := s.unwrapKey(t, wk.Subject, wk.Wrapped)
			if err != nil {
				return nil, err
			}
			nonce := make([]byte, tk.aead.NonceSize(), tk.aead.NonceSize()+len(raw)+tk.aead.Overhead())
			if _, err := io.ReadFull(k.opts.Rand, nonce); err != nil {
				return nil, err
			}
			w := tk.aead.Seal(nonce, nonce, raw, transportAAD(tenant, wk.Subject, wk.Version))
			env.Keys = append(env.Keys, EnvelopeKey{Type: wk.Subject.Type, ID: wk.Subject.ID, Version: wk.Version, Wrapped: w})
		}
	}
	return env, nil
}

// Unsealer returns a sealer that opens values with the keys of an envelope
// only: it neither reads the key store nor creates keys.
func (k *Keyring) Unsealer(ctx context.Context, tenant port.Tenant, env *Envelope) (*Sealer, error) {
	aead, err := k.openedTransport(ctx, tenant, env.Transport)
	if err != nil {
		return nil, err
	}
	s := &Sealer{k: k, tenant: tenant, env: map[port.SubjectRef]subjectKey{}}
	n := aead.NonceSize()
	for _, ek := range env.Keys {
		ref := port.SubjectRef{Type: ek.Type, ID: ek.ID}
		if len(ek.Wrapped) < n+aead.Overhead() {
			return nil, ErrTampered
		}
		raw, err := aead.Open(nil, ek.Wrapped[:n], ek.Wrapped[n:], transportAAD(tenant, ref, ek.Version))
		if err != nil {
			return nil, ErrTampered
		}
		a, err := newAEAD(raw)
		if err != nil {
			return nil, err
		}
		s.env[ref] = subjectKey{version: ek.Version, aead: a}
	}
	return s, nil
}

// transportKey returns this process's transport key of a tenant, a fresh
// one after the tenant keys' lifetime.
func (k *Keyring) transportKey(ctx context.Context, tenant port.Tenant) (*transport, error) {
	now := k.opts.Now()
	k.transports.mu.Lock()
	t := k.transports.own[tenant]
	k.transports.mu.Unlock()
	if t != nil && now.Before(t.expires) {
		return t, nil
	}
	raw := randomKey(k.opts.Rand)
	w, err := k.kms.Wrap(ctx, TransportKeyContext(tenant), raw)
	if err != nil {
		return nil, fmt.Errorf("pii: KMS: %w", err)
	}
	a, err := newAEAD(raw)
	if err != nil {
		return nil, err
	}
	t = &transport{wrapped: w, aead: a, expires: now.Add(k.opts.TenantTTL)}
	k.transports.mu.Lock()
	if k.transports.own == nil {
		k.transports.own = map[port.Tenant]*transport{}
	}
	k.transports.own[tenant] = t
	k.transports.mu.Unlock()
	return t, nil
}

// openedTransport unwraps another process's transport key, once.
func (k *Keyring) openedTransport(ctx context.Context, tenant port.Tenant, wrapped []byte) (cipher.AEAD, error) {
	key := string(tenant) + "\x00" + string(wrapped)
	k.transports.mu.Lock()
	a := k.transports.opened[key]
	k.transports.mu.Unlock()
	if a != nil {
		return a, nil
	}
	raw, err := k.kms.Unwrap(ctx, TransportKeyContext(tenant), wrapped)
	if err != nil {
		return nil, fmt.Errorf("pii: the transport key of %q: %w", tenant, err)
	}
	if a, err = newAEAD(raw); err != nil {
		return nil, err
	}
	k.transports.mu.Lock()
	if k.transports.opened == nil || len(k.transports.opened) > 1024 {
		k.transports.opened = map[string]cipher.AEAD{} // the old ones expired with their senders' lifetimes
	}
	k.transports.opened[key] = a
	k.transports.mu.Unlock()
	return a, nil
}

func transportAAD(tenant port.Tenant, ref port.SubjectRef, v uint32) []byte {
	b := cacheKey([]byte("reasonr/transport-key\x00"), tenant, ref)
	return binary.BigEndian.AppendUint32(b, v)
}
