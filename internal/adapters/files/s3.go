package files

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	reasonr "github.com/reasonr-lang/reasonr-compiler"

	kind "github.com/reasonr-lang/reasonr-engine/internal/kindcore"
	"github.com/reasonr-lang/reasonr-engine/port"
)

// S3 keeps files in a bucket of an S3-compatible store (compiler plan
// 0042, P2): RustFS on premises, S3 itself or a cloud's, a customer's own.
// A file is the object <tenant>/<id> with its metadata beside it in
// <tenant>/<id>.json, as the directory store keeps them; the requests are
// signed by AWS Signature Version 4.
type S3 struct {
	// Endpoint is the store's address: http://rustfs:9000,
	// https://s3.eu-central-1.amazonaws.com.
	Endpoint string
	Region   string
	Bucket   string
	// AccessKey and SecretKey are the credentials.
	AccessKey, SecretKey string
	// PathStyle addresses the bucket in the path (endpoint/bucket/key), as
	// RustFS and most stores on premises want; otherwise as a host
	// (bucket.endpoint/key).
	PathStyle bool
	Client    *http.Client
	// now is the clock of the signatures; tests set it.
	now func() time.Time
}

var _ kind.FileStore = (*S3)(nil)

func (s *S3) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

func (s *S3) key(tenant port.Tenant, id string) (string, error) {
	if !validID(id) {
		return "", kind.ErrNoFile
	}
	t := string(tenant)
	if t == "" || strings.ContainsAny(t, "/\\") || t == "." || t == ".." {
		return "", fmt.Errorf("files: invalid tenant %q", t)
	}
	return t + "/" + id, nil
}

// object is a request's URL for a key (the bucket's when key is "").
func (s *S3) object(key string, q url.Values) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(s.Endpoint, "/"))
	if err != nil {
		return nil, err
	}
	if s.PathStyle {
		u.Path = "/" + s.Bucket + "/" + key
	} else {
		u.Host = s.Bucket + "." + u.Host
		u.Path = "/" + key
	}
	u.RawQuery = q.Encode()
	return u, nil
}

// do sends a signed request and returns the response; a status other than
// want is an error (404 is kind.ErrNoFile).
func (s *S3) do(ctx context.Context, method, key string, q url.Values, body []byte, header http.Header, want ...int) (*http.Response, error) {
	u, err := s.object(key, q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	s.sign(req, body)
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("files: s3 %s %s: %w", method, key, err)
	}
	for _, w := range want {
		if resp.StatusCode == w {
			return resp, nil
		}
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode == http.StatusNotFound {
		return nil, kind.ErrNoFile
	}
	return nil, fmt.Errorf("files: s3 %s %s: %s: %s", method, key, resp.Status, strings.TrimSpace(string(msg)))
}

func (s *S3) Put(ctx context.Context, tenant port.Tenant, name, media, owner string, r io.Reader, max int64) (reasonr.File, error) {
	data, err := read(r, max)
	if err != nil {
		return reasonr.File{}, err
	}
	f := reasonr.File{ID: newID(), Media: media, Size: int64(len(data)), Name: name}
	key, err := s.key(tenant, f.ID)
	if err != nil {
		return reasonr.File{}, err
	}
	h := http.Header{"Content-Type": {cmpOr(media, "application/octet-stream")}}
	resp, err := s.do(ctx, http.MethodPut, key, nil, data, h, http.StatusOK)
	if err != nil {
		return reasonr.File{}, err
	}
	resp.Body.Close()
	return f, s.putMeta(ctx, key, dirMeta{File: f, Owner: owner, At: time.Now().UTC()})
}

// Restore stores a file with its value, taken (kind.FileRestorer).
func (s *S3) Restore(ctx context.Context, tenant port.Tenant, f reasonr.File, data []byte) error {
	key, err := s.key(tenant, f.ID)
	if err != nil {
		return fmt.Errorf("files: the identifier %q of a restored file: %w", f.ID, err)
	}
	h := http.Header{"Content-Type": {cmpOr(f.Media, "application/octet-stream")}}
	resp, err := s.do(ctx, http.MethodPut, key, nil, data, h, http.StatusOK)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return s.putMeta(ctx, key, dirMeta{File: f, At: time.Now().UTC(), Attached: true})
}

func (s *S3) putMeta(ctx context.Context, key string, m dirMeta) error {
	meta, _ := json.Marshal(m)
	resp, err := s.do(ctx, http.MethodPut, key+".json", nil, meta, http.Header{"Content-Type": {"application/json"}}, http.StatusOK)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (s *S3) meta(ctx context.Context, key string) (dirMeta, error) {
	resp, err := s.do(ctx, http.MethodGet, key+".json", nil, nil, nil, http.StatusOK)
	if err != nil {
		return dirMeta{}, err
	}
	defer resp.Body.Close()
	var m dirMeta
	return m, json.NewDecoder(resp.Body).Decode(&m)
}

func (s *S3) Stat(ctx context.Context, tenant port.Tenant, id string) (reasonr.File, error) {
	key, err := s.key(tenant, id)
	if err != nil {
		return reasonr.File{}, err
	}
	m, err := s.meta(ctx, key)
	return m.File, err
}

func (s *S3) Owner(ctx context.Context, tenant port.Tenant, id string) (string, error) {
	key, err := s.key(tenant, id)
	if err != nil {
		return "", err
	}
	m, err := s.meta(ctx, key)
	return m.Owner, err
}

func (s *S3) Open(ctx context.Context, tenant port.Tenant, id string) (io.ReadCloser, reasonr.File, error) {
	key, err := s.key(tenant, id)
	if err != nil {
		return nil, reasonr.File{}, err
	}
	m, err := s.meta(ctx, key)
	if err != nil {
		return nil, m.File, err
	}
	resp, err := s.do(ctx, http.MethodGet, key, nil, nil, nil, http.StatusOK)
	if err != nil {
		return nil, m.File, err
	}
	return resp.Body, m.File, nil
}

func (s *S3) Attach(ctx context.Context, tenant port.Tenant, ids []string) error {
	for _, id := range ids {
		key, err := s.key(tenant, id)
		if err != nil {
			continue
		}
		m, err := s.meta(ctx, key)
		if errors.Is(err, kind.ErrNoFile) || err == nil && m.Attached {
			continue
		}
		if err != nil {
			return err
		}
		m.Attached = true
		if err := s.putMeta(ctx, key, m); err != nil {
			return err
		}
	}
	return nil
}

// listing is a page of ListObjectsV2.
type listing struct {
	Contents []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

func (s *S3) sealedFor(ctx context.Context, tenant port.Tenant, id string) (*port.SubjectRef, error) {
	key, err := s.key(tenant, id)
	if err != nil {
		return nil, err
	}
	m, err := s.meta(ctx, key)
	return m.Sealed, err
}

func (s *S3) replace(ctx context.Context, tenant port.Tenant, id string, data []byte, subj port.SubjectRef) error {
	key, err := s.key(tenant, id)
	if err != nil {
		return err
	}
	m, err := s.meta(ctx, key)
	if err != nil {
		return err
	}
	resp, err := s.do(ctx, http.MethodPut, key, nil, data, http.Header{"Content-Type": {"application/octet-stream"}}, http.StatusOK)
	if err != nil {
		return err
	}
	resp.Body.Close()
	m.Sealed = &subj
	return s.putMeta(ctx, key, m)
}

// Census releases the tenant's taken files no row references and takes
// again the released ones a row references (kind.FileCensus).
func (s *S3) Census(ctx context.Context, tenant port.Tenant, refs map[string]bool) (int, error) {
	if _, err := s.key(tenant, strings.Repeat("0", 32)); err != nil {
		return 0, err
	}
	n := 0
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {string(tenant) + "/"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil, nil, http.StatusOK)
		if err != nil {
			return n, err
		}
		var page listing
		err = xml.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return n, fmt.Errorf("files: s3 list: %w", err)
		}
		for _, c := range page.Contents {
			key, ok := strings.CutSuffix(c.Key, ".json")
			if !ok {
				continue
			}
			_, id, ok := strings.Cut(key, "/")
			if !ok || !validID(id) {
				continue
			}
			m, err := s.meta(ctx, key)
			if err != nil {
				continue
			}
			switch {
			case m.Attached && !refs[id]:
				m.Attached, m.At = false, time.Now().UTC()
				n++
			case !m.Attached && refs[id]:
				m.Attached = true
			default:
				continue
			}
			if err := s.putMeta(ctx, key, m); err != nil {
				return n, err
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return n, nil
		}
		token = page.NextContinuationToken
	}
}

// Sweep removes the uploads of every tenant no command took that were
// stored before the time.
func (s *S3) Sweep(ctx context.Context, before time.Time) (int, error) {
	n := 0
	token := ""
	for {
		q := url.Values{"list-type": {"2"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil, nil, http.StatusOK)
		if err != nil {
			return n, err
		}
		var page listing
		err = xml.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return n, fmt.Errorf("files: s3 list: %w", err)
		}
		for _, c := range page.Contents {
			key, ok := strings.CutSuffix(c.Key, ".json")
			if !ok {
				continue
			}
			tenant, id, ok := strings.Cut(key, "/")
			if !ok || !validID(id) {
				continue
			}
			m, err := s.meta(ctx, key)
			if err != nil || m.Attached || m.At.IsZero() || !m.At.Before(before) {
				continue
			}
			_ = tenant
			if r, err := s.do(ctx, http.MethodDelete, key, nil, nil, nil, http.StatusNoContent, http.StatusOK); err == nil {
				r.Body.Close()
			}
			if r, err := s.do(ctx, http.MethodDelete, key+".json", nil, nil, nil, http.StatusNoContent, http.StatusOK); err == nil {
				r.Body.Close()
				n++
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return n, nil
		}
		token = page.NextContinuationToken
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sign signs a request by AWS Signature Version 4 (the service s3).
func (s *S3) sign(req *http.Request, body []byte) {
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	t := now().UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payload)
	req.Header.Set("Host", req.URL.Host)

	var names []string
	headers := map[string]string{}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			names = append(names, lk)
			headers[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, n := range names {
		canonHeaders.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{
		req.Method,
		escapePath(req.URL.EscapedPath()),
		canonicalQuery(req.URL.Query()),
		canonHeaders.String(),
		signed,
		payload,
	}, "\n")
	cs := sha256.Sum256([]byte(canonical))
	scope := day + "/" + s.Region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(cs[:])
	k := hmacSHA256([]byte("AWS4"+s.SecretKey), day)
	k = hmacSHA256(k, s.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// escapePath is a path as SigV4 wants it: every segment URI-encoded once.
func escapePath(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// canonicalQuery is the query sorted by key, each part URI-encoded with
// %20 for a space.
func canonicalQuery(q url.Values) string {
	var keys []string
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k)+"="+uriEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func uriEncode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// MakeBucket makes the bucket if it is not there.
func (s *S3) MakeBucket(ctx context.Context) error {
	resp, err := s.do(ctx, http.MethodPut, "", nil, nil, nil, http.StatusOK, http.StatusConflict)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
