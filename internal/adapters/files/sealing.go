package files

import (
	"bytes"
	"context"
	"errors"
	"io"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/internal/pii"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// sealable is a store that keeps a file's content sealed: Memory, Dir, S3.
type sealable interface {
	sealedFor(ctx context.Context, tenant port.Tenant, id string) (*port.SubjectRef, error)
	replace(ctx context.Context, tenant port.Tenant, id string, data []byte, subj port.SubjectRef) error
}

// Sealing keeps the files of sensitive fields sealed with their subject's
// key (compiler plan 0049, D5): the kernel seals a file a command puts into
// such a field before the commit, and Open opens it. Forget destroys the
// key: the file then reads as none, at once, in the store and in its
// backups; the census releases it, as no row references it any more.
type Sealing struct {
	kind.FileStore
	Ring *pii.Keyring
}

var (
	_ kind.FileSealer   = Sealing{}
	_ kind.FileCensus   = Sealing{}
	_ kind.FileRestorer = Sealing{}
)

// fileOwner and the file's id are the sealed content's AAD: it cannot be
// moved to another file.
const fileOwner = "file"

// SealFor seals a file's content with the subject's key; a file sealed
// already, or one of a store that cannot seal, stays as it is.
func (s Sealing) SealFor(ctx context.Context, tenant port.Tenant, id string, subj port.SubjectRef) error {
	st, ok := s.FileStore.(sealable)
	if !ok {
		return nil
	}
	if cur, err := st.sealedFor(ctx, tenant, id); err != nil || cur != nil {
		if errors.Is(err, kind.ErrNoFile) {
			return nil
		}
		return err
	}
	r, _, err := s.FileStore.Open(ctx, tenant, id)
	if err != nil {
		return err
	}
	plain, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return err
	}
	sealer := s.Ring.Sealer(tenant)
	sealed, err := sealer.Seal(ctx, nil, subj, fileOwner, id, plain)
	if err != nil {
		return err
	}
	sealer.Publish()
	return st.replace(ctx, tenant, id, sealed, subj)
}

// Open opens a sealed file with its subject's key; a forgotten subject's
// file is none.
func (s Sealing) Open(ctx context.Context, tenant port.Tenant, id string) (io.ReadCloser, reasonr.File, error) {
	r, f, err := s.FileStore.Open(ctx, tenant, id)
	if err != nil {
		return r, f, err
	}
	st, ok := s.FileStore.(sealable)
	if !ok {
		return r, f, nil
	}
	subj, err := st.sealedFor(ctx, tenant, id)
	if err != nil || subj == nil {
		return r, f, err
	}
	sealed, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return nil, f, err
	}
	plain, ok, err := s.Ring.Sealer(tenant).Open(ctx, nil, *subj, fileOwner, id, sealed)
	if err != nil {
		return nil, f, err
	}
	if !ok {
		return nil, f, kind.ErrNoFile
	}
	return io.NopCloser(bytes.NewReader(plain)), f, nil
}

// Census is the store's (kind.FileCensus).
func (s Sealing) Census(ctx context.Context, tenant port.Tenant, refs map[string]bool) (int, error) {
	if c, ok := s.FileStore.(kind.FileCensus); ok {
		return c.Census(ctx, tenant, refs)
	}
	return 0, nil
}

// Restore is the store's (kind.FileRestorer): a restored file is in the
// clear until a command puts it into a sensitive field again.
func (s Sealing) Restore(ctx context.Context, tenant port.Tenant, f reasonr.File, data []byte) error {
	if r, ok := s.FileStore.(kind.FileRestorer); ok {
		return r.Restore(ctx, tenant, f, data)
	}
	return errors.New("files: the store restores no files")
}
