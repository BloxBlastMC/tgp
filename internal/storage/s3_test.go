package storage

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The "GET Object" example from the AWS Signature Version 4 documentation.
func TestSignV4AWSExample(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	tm, _ := time.Parse("20060102T150405Z", "20130524T000000Z")
	signV4(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", emptySHA256, tm)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("authorization:\n got %s\nwant %s", got, want)
	}
}

// fakeS3 is an in-memory, path-style S3 that checks request signatures.
type fakeS3 struct {
	t       *testing.T
	mu      sync.Mutex
	objects map[string][]byte
	secret  string
	// Multipart uploads in progress: upload ID -> part number -> data.
	uploads      map[string]map[int][]byte
	nextUpload   int
	created      int
	aborted      int
	failComplete bool
}

func (f *fakeS3) verify(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	i := strings.Index(auth, "SignedHeaders=")
	if i < 0 {
		return false
	}
	signed := strings.Split(strings.SplitN(auth[i+len("SignedHeaders="):], ",", 2)[0], ";")
	clone, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for _, h := range signed {
		if h != "host" {
			clone.Header.Set(h, r.Header.Get(h))
		}
	}
	tm, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return false
	}
	signV4(clone, "AK", f.secret, "us-east-1", r.Header.Get("X-Amz-Content-Sha256"), tm)
	return clone.Header.Get("Authorization") == auth
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !f.verify(r) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<Error><Code>SignatureDoesNotMatch</Code><Message>bad signature</Message></Error>")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/bucket")
	key := strings.TrimPrefix(path, "/")
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		if f.uploads == nil {
			f.uploads = map[string]map[int][]byte{}
		}
		f.nextUpload++
		f.created++
		id := fmt.Sprintf("up-%d", f.nextUpload)
		f.uploads[id] = map[int][]byte{}
		_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>"+id+"</UploadId></InitiateMultipartUploadResult>")
	case r.Method == http.MethodPut && q.Has("uploadId"):
		parts, ok := f.uploads[q.Get("uploadId")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchUpload</Code></Error>")
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || int64(len(b)) != r.ContentLength {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n, _ := strconv.Atoi(q.Get("partNumber"))
		parts[n] = b
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d-%d"`, n, len(b)))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		parts, ok := f.uploads[q.Get("uploadId")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchUpload</Code></Error>")
			return
		}
		var cu completeUpload
		if err := xml.NewDecoder(r.Body).Decode(&cu); err != nil {
			f.t.Error(err)
		}
		if f.failComplete {
			_, _ = io.WriteString(w, "<Error><Code>InternalError</Code><Message>try again</Message></Error>")
			return
		}
		var obj []byte
		for i, p := range cu.Parts {
			if p.PartNumber != i+1 || p.ETag != fmt.Sprintf(`"etag-%d-%d"`, p.PartNumber, len(parts[p.PartNumber])) {
				f.t.Errorf("part %d: %+v", i+1, p)
			}
			obj = append(obj, parts[p.PartNumber]...)
		}
		f.objects[key] = obj
		delete(f.uploads, q.Get("uploadId"))
		_, _ = io.WriteString(w, "<CompleteMultipartUploadResult><Key>"+key+"</Key></CompleteMultipartUploadResult>")
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(f.uploads, q.Get("uploadId"))
		f.aborted++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		if int64(len(b)) != r.ContentLength {
			f.t.Errorf("content length %d, body %d", r.ContentLength, len(b))
		}
		f.objects[key] = b
	case r.Method == http.MethodGet && key == "":
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, q.Get("prefix")) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		// Two keys per page to exercise continuation.
		start := 0
		if tok := q.Get("continuation-token"); tok != "" {
			start = sort.SearchStrings(keys, tok)
		}
		end := min(start+2, len(keys))
		var out bytes.Buffer
		out.WriteString("<ListBucketResult>")
		for _, k := range keys[start:end] {
			out.WriteString("<Contents><Key>" + k + "</Key></Contents>")
		}
		if end < len(keys) {
			out.WriteString("<IsTruncated>true</IsTruncated><NextContinuationToken>" + keys[end] + "</NextContinuationToken>")
		}
		out.WriteString("</ListBucketResult>")
		_, _ = w.Write(out.Bytes())
	case r.Method == http.MethodGet:
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
			return
		}
		_, _ = w.Write(b)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && q.Has("delete"):
		if r.Header.Get("Content-Md5") == "" {
			f.t.Error("DeleteObjects without Content-MD5")
		}
		var dr deleteRequest
		if err := xml.NewDecoder(r.Body).Decode(&dr); err != nil {
			f.t.Error(err)
		}
		for _, o := range dr.Objects {
			delete(f.objects, o.Key)
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestS3(t *testing.T) {
	ctx := context.Background()
	f := &fakeS3{t: t, objects: map[string][]byte{}, secret: "SK"}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s, err := NewS3(S3Config{Endpoint: srv.URL, Bucket: "bucket", Prefix: "/tgp/", AccessKey: "AK", SecretKey: "SK", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "a/1", strings.NewReader("one"), 3); err != nil {
		t.Fatal(err)
	}
	// Unknown size (small enough for one PUT).
	for _, k := range []string{"a/2", "a/3 x+y", "a/4", "b/1"} {
		if err := s.Put(ctx, k, io.MultiReader(strings.NewReader("data-"), strings.NewReader(k)), -1); err != nil {
			t.Fatal(k, err)
		}
	}
	if _, ok := f.objects["tgp/a/3 x+y"]; !ok {
		t.Fatalf("objects: %v", f.objects)
	}
	r, err := s.Get(ctx, "a/3 x+y")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	r.Close()
	if string(b) != "data-a/3 x+y" {
		t.Fatalf("get: %q", b)
	}
	if _, err := s.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := s.Delete(ctx, "a/1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "a/1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePrefix(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if len(f.objects) != 1 || f.objects["tgp/b/1"] == nil {
		t.Fatalf("after delete prefix: %v", f.objects)
	}
	if err := s.Put(ctx, "../x", strings.NewReader(""), 0); err == nil {
		t.Fatal("bad key accepted")
	}

	bad, _ := NewS3(S3Config{Endpoint: srv.URL, Bucket: "bucket", AccessKey: "AK", SecretKey: "wrong", PathStyle: true})
	var se *S3Error
	if err := bad.Check(ctx); !errors.As(err, &se) || se.Code != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret: %v", err)
	}
}

func TestS3VirtualHostURL(t *testing.T) {
	s, err := NewS3(S3Config{Region: "eu-west-1", Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.url("x/y", nil).String(); got != "https://bkt.s3.eu-west-1.amazonaws.com/x/y" {
		t.Fatal(got)
	}
	if got := s.url("", url.Values{"list-type": {"2"}, "prefix": {"a b"}}).String(); got != "https://bkt.s3.eu-west-1.amazonaws.com/?list-type=2&prefix=a%20b" {
		t.Fatal(got)
	}
}

type failingReader struct {
	r   io.Reader
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		return n, f.err
	}
	return n, err
}

func TestS3Multipart(t *testing.T) {
	ctx := context.Background()
	f := &fakeS3{t: t, objects: map[string][]byte{}, secret: "SK"}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s, err := NewS3(S3Config{Endpoint: srv.URL, Bucket: "bucket", AccessKey: "AK", SecretKey: "SK", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	s.maxPut, s.partSize = 10, 4
	get := func(key string) string {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		return string(f.objects[key])
	}

	// Known size over the single-PUT limit: parts stream from the reader.
	if err := s.Put(ctx, "big", strings.NewReader("0123456789a"), 11); err != nil {
		t.Fatal(err)
	}
	if got := get("big"); got != "0123456789a" || f.created != 1 {
		t.Fatalf("known size: %q, %d uploads", got, f.created)
	}
	// Unknown size: one PUT if it fits in a part, else parts.
	if err := s.Put(ctx, "small", io.MultiReader(strings.NewReader("abc")), -1); err != nil {
		t.Fatal(err)
	}
	if got := get("small"); got != "abc" || f.created != 1 {
		t.Fatalf("small unknown size: %q, %d uploads", got, f.created)
	}
	for _, body := range []string{"abcd", "abcdefgh", "abcdefghijk"} {
		if err := s.Put(ctx, "u", io.MultiReader(strings.NewReader(body)), -1); err != nil {
			t.Fatal(err)
		}
		if got := get("u"); got != body {
			t.Fatalf("unknown size: %q, want %q", got, body)
		}
	}

	// Failures abort the upload and store nothing.
	boom := errors.New("boom")
	if err := s.Put(ctx, "fail1", &failingReader{strings.NewReader("abcdefghij"), boom}, -1); !errors.Is(err, boom) {
		t.Fatalf("failing reader: %v", err)
	}
	if err := s.Put(ctx, "fail2", strings.NewReader("short"), 20); err == nil {
		t.Fatal("short body accepted")
	}
	f.failComplete = true
	var se *S3Error
	if err := s.Put(ctx, "fail3", strings.NewReader("abcdefghijkl"), 12); !errors.As(err, &se) || se.Code != "InternalError" {
		t.Fatalf("failed completion: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range []string{"fail1", "fail2", "fail3"} {
		if _, ok := f.objects[k]; ok {
			t.Errorf("%s stored", k)
		}
	}
	if len(f.uploads) != 0 || f.aborted != 3 {
		t.Fatalf("uploads left %d, aborted %d", len(f.uploads), f.aborted)
	}
}

// discardS3 accepts multipart uploads and throws the data away, checking
// only each part's length.
type discardS3 struct {
	mu    sync.Mutex
	parts []int64
}

func (d *discardS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		n, _ := io.Copy(io.Discard, r.Body)
		d.mu.Lock()
		d.parts = append(d.parts, n)
		d.mu.Unlock()
		w.Header().Set("ETag", `"e"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		_, _ = io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, `<CompleteMultipartUploadResult><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

// trickleReader yields at most 1000 bytes per Read, n in all.
type trickleReader struct{ n int }

func (t *trickleReader) Read(p []byte) (int, error) {
	if t.n == 0 {
		return 0, io.EOF
	}
	m := min(len(p), 1000, t.n)
	t.n -= m
	return m, nil
}

// An upload of unknown size buffers exactly one part.
func TestS3UnknownSizeMemory(t *testing.T) {
	d := &discardS3{}
	srv := httptest.NewServer(d)
	defer srv.Close()
	s, err := NewS3(S3Config{Endpoint: srv.URL, Bucket: "bucket", AccessKey: "AK", SecretKey: "SK", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	const total = 3*s3PartSize + 12345
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := s.Put(context.Background(), "big", &trickleReader{n: total}, -1); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := fmt.Sprint(d.parts); got != fmt.Sprint([]int64{s3PartSize, s3PartSize, s3PartSize, 12345}) {
		t.Fatalf("parts %s", got)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > s3PartSize+s3PartSize/2 {
		t.Fatalf("allocated %d MiB for %d MiB parts", alloc>>20, s3PartSize>>20)
	}
}
