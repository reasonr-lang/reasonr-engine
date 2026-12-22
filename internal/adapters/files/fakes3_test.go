package files

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 is an S3-compatible service in the test's process: path-style
// buckets, objects, ListObjectsV2 by pages of page keys, and the requests'
// signatures checked against the secret key (AWS Signature Version 4).
type fakeS3 struct {
	access, secret string
	page           int
	mu             sync.Mutex
	buckets        map[string]map[string][]byte
}

func newFakeS3(t *testing.T) (*fakeS3, *httptest.Server) {
	f := &fakeS3{access: "reasonr", secret: "reasonr-secret", page: 3, buckets: map[string]map[string][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if !f.signed(r, body) {
		http.Error(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>", http.StatusForbidden)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	objects, ok := f.buckets[bucket]
	switch {
	case key == "" && r.Method == http.MethodPut:
		if ok {
			http.Error(w, "<Error><Code>BucketAlreadyOwnedByYou</Code></Error>", http.StatusConflict)
			return
		}
		f.buckets[bucket] = map[string][]byte{}
	case !ok:
		http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
	case key == "" && r.Method == http.MethodGet:
		f.list(w, r, objects)
	case r.Method == http.MethodPut:
		objects[key] = body
	case r.Method == http.MethodGet:
		data, ok := objects[key]
		if !ok {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodDelete:
		delete(objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "", http.StatusMethodNotAllowed)
	}
}

// list is a page of ListObjectsV2: the keys with the prefix after the
// continuation token — the last key of the page before, as S3's own goes
// on after a key, whatever was deleted meanwhile — and a token for the next
// page.
func (f *fakeS3) list(w http.ResponseWriter, r *http.Request, objects map[string][]byte) {
	q := r.URL.Query()
	var keys []string
	for k := range objects {
		if strings.HasPrefix(k, q.Get("prefix")) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	after := q.Get("continuation-token")
	from := sort.SearchStrings(keys, after)
	if from < len(keys) && keys[from] == after {
		from++
	}
	type content struct {
		Key string `xml:"Key"`
	}
	var out struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		Contents              []content `xml:"Contents"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
	}
	for i := from; i < len(keys) && i < from+f.page; i++ {
		out.Contents = append(out.Contents, content{keys[i]})
	}
	if from+f.page < len(keys) {
		out.IsTruncated, out.NextContinuationToken = true, keys[from+f.page-1]
	}
	_ = xml.NewEncoder(w).Encode(out)
}

// signed checks the request's signature: signed again with the secret key
// at its own time, it is the same.
func (f *fakeS3) signed(r *http.Request, body []byte) bool {
	at, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return false
	}
	again, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), bytes.NewReader(body))
	if ct := r.Header.Get("Content-Type"); ct != "" {
		again.Header.Set("Content-Type", ct)
	}
	s := &S3{Region: "us-east-1", AccessKey: f.access, SecretKey: f.secret, now: func() time.Time { return at }}
	s.sign(again, body)
	return again.Header.Get("Authorization") == r.Header.Get("Authorization")
}
