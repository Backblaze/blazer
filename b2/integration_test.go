// Copyright 2016, the Blazer authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package b2

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Backblaze/blazer/base"
	"github.com/Backblaze/blazer/internal/b2types"
	"github.com/Backblaze/blazer/internal/blog"
	"github.com/Backblaze/blazer/x/transport"
)

const (
	apiID  = "B2_APPLICATION_KEY_ID"
	apiKey = "B2_APPLICATION_KEY"

	errVar = "B2_TRANSIENT_ERRORS"
)

// A successful live create whose reply is lost must not create another key.
func TestOutcomeUnknownKeyCreationLive(t *testing.T) {
	id, secret := os.Getenv(apiID), os.Getenv(apiKey)
	if id == "" || secret == "" {
		t.Skip("B2_APPLICATION_KEY_ID or B2_APPLICATION_KEY unset")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	name := fmt.Sprintf("outcome-unknown-%s-%d", uniq, time.Now().UnixNano())
	var attempts, faultAt atomic.Int64
	trip := bucketInfoRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Blazer-Method") != "b2_create_key" {
			return defaultTransport.RoundTrip(req)
		}
		attempt := attempts.Add(1)
		resp, err := defaultTransport.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusOK && faultAt.CompareAndSwap(0, attempt) {
			// Consume the real successful reply without returning its key material.
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return nil, io.EOF
		}
		return resp, err
	})
	client, err := NewClient(ctx, id, secret, append([]ClientOption{Transport(trip)}, endpointOpts()...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		for pass := 0; pass < 2; pass++ {
			var matches []*Key
			var cursor string
			for {
				keys, next, err := client.ListKeys(cleanup, 1000, cursor)
				if err != nil && err != io.EOF {
					t.Errorf("cleanup ListKeys: %v", err)
					return
				}
				for _, key := range keys {
					if key.Name() == name {
						matches = append(matches, key)
					}
				}
				if err == io.EOF || next == "" {
					break
				}
				cursor = next
			}
			if pass == 1 {
				if len(matches) != 0 {
					t.Errorf("cleanup left %d test keys", len(matches))
				}
				return
			}
			for _, key := range matches {
				if err := key.Delete(cleanup); err != nil {
					t.Errorf("cleanup Delete: %v", err)
				}
			}
		}
	})
	_, err = client.CreateKey(ctx, name, Capabilities("listFiles"), Lifetime(time.Hour))
	if faultAt.Load() == 0 {
		t.Fatal("did not observe a successful create to inject the lost reply")
	}
	if got, want := attempts.Load(), faultAt.Load(); got != want {
		t.Errorf("create attempts=%d, want %d (no replay after the lost reply)", got, want)
	}
	if base.Action(err) != base.OutcomeUnknown || !errors.Is(err, base.ErrOutcomeUnknown) || !errors.Is(err, io.EOF) {
		t.Errorf("CreateKey error=%v action=%v, want outcome unknown wrapping EOF", err, base.Action(err))
	}
}

func TestReadWriteLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	sobj, wsha, err := writeFile(ctx, bucket, smallFileName, 1e6-42, 1e8)
	if err != nil {
		t.Fatal(err)
	}

	lobj, wshaL, err := writeFile(ctx, bucket, largeFileName, 5e6+5e4, 5e6)
	if err != nil {
		t.Fatal(err)
	}

	if err := readFile(ctx, lobj, wshaL, 1e6, 10); err != nil {
		t.Error(err)
	}

	if err := readFile(ctx, sobj, wsha, 1e5, 10); err != nil {
		t.Error(err)
	}

	iter := bucket.List(ctx, ListHidden())
	for iter.Next() {
		if err := iter.Object().Delete(ctx); err != nil {
			t.Error(err)
		}
	}
	if err := iter.Err(); err != nil {
		t.Error(err)
	}
}

func TestReaderPinsVersionLive(t *testing.T) {
	bucket, done := startLiveTest(context.Background(), t)
	defer done()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	const name = "pinned-version"
	old := bucket.Object(name)
	write := func(object *Object, body string) {
		t.Helper()
		writer := object.NewWriter(ctx)
		if _, err := io.WriteString(writer, body); err != nil {
			_ = writer.Close()
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(old, "AAAAAAAA")
	reader := bucket.Object(name).NewReader(ctx)
	reader.ChunkSize, reader.ConcurrentDownloads = 4, 1
	defer func() { _ = reader.Close() }()
	first := make([]byte, 4)
	if _, err := io.ReadFull(reader, first); err != nil || string(first) != "AAAA" {
		t.Fatalf("first chunk = %q, %v; want AAAA, nil", first, err)
	}
	write(bucket.Object(name), "BBBBBBBB")
	rest, err := io.ReadAll(reader)
	if err != nil || string(rest) != "AAAA" {
		t.Fatalf("remaining old version = %q, %v; want AAAA, nil", rest, err)
	}
	historical := old.NewReader(ctx)
	historical.ChunkSize, historical.ConcurrentDownloads = 3, 3
	defer func() { _ = historical.Close() }()
	got, err := io.ReadAll(historical)
	if err != nil || string(got) != "AAAAAAAA" {
		t.Fatalf("historical handle = %q, %v; want AAAAAAAA, nil", got, err)
	}
}

func TestReaderFromLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	table := []struct {
		size, pos      int64
		csize, writers int
	}{
		{
			// that it works at all
			size: 10,
		},
		{
			// large uploads
			size:    15e6 + 10,
			csize:   5e6,
			writers: 2,
		},
		{
			// an excess of writers
			size:    50e6,
			csize:   5e6,
			writers: 12,
		},
		{
			// Honor the source offset: io.ReaderFrom consumes the remaining
			// 200 bytes from position 50, not all 250 bytes from the start.
			size: 250,
			pos:  50,
		},
	}

	for i, e := range table {
		rs := &zReadSeeker{pos: e.pos, size: e.size}
		o := bucket.Object(fmt.Sprintf("writer.%d", i))
		w := o.NewWriter(ctx)
		w.ChunkSize = e.csize
		w.ConcurrentUploads = e.writers
		n, err := w.ReadFrom(rs)
		if err != nil {
			t.Errorf("ReadFrom(): %v", err)
		}
		want := e.size - e.pos
		if n != want {
			t.Errorf("ReadFrom(): got %d bytes, wanted %d bytes", n, want)
		}
		if err := w.Close(); err != nil {
			t.Errorf("w.Close(): %v", err)
			continue
		}

		r := o.NewReader(ctx)
		h := sha1.New()
		rn, err := io.Copy(h, r)
		if err != nil {
			t.Errorf("Read from B2: %v", err)
		}
		if rn != n {
			t.Errorf("Read from B2: got %d bytes, want %d bytes", rn, n)
		}
		if err, ok := r.Verify(); ok && err != nil {
			t.Errorf("Read from B2: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("r.Close(): %v", err)
		}

		hex := fmt.Sprintf("%x", h.Sum(nil))
		attrs, err := o.Attrs(ctx)
		if err != nil {
			t.Errorf("Attrs(): %v", err)
			continue
		}
		if attrs.SHA1 == "none" {
			continue
		}
		if hex != attrs.SHA1 {
			t.Errorf("SHA1: got %q, want %q", hex, attrs.SHA1)
		}
	}
}
func TestHideShowLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	// write a file
	obj, _, err := writeFile(ctx, bucket, smallFileName, 1e6+42, 1e8)
	if err != nil {
		t.Fatal(err)
	}

	got, err := countObjects(bucket.List(ctx))
	if err != nil {
		t.Error(err)
	}
	if got != 1 {
		t.Fatalf("got %d objects, wanted 1", got)
	}

	// When the hide marker and the object it's hiding were created within the
	// same second, they can be sorted in the wrong order, causing the object to
	// fail to be hidden.
	time.Sleep(1500 * time.Millisecond)

	// hide the file
	if err := obj.Hide(ctx); err != nil {
		t.Fatal(err)
	}

	got, err = countObjects(bucket.List(ctx))
	if err != nil {
		t.Error(err)
	}
	if got != 0 {
		t.Fatalf("got %d objects, wanted 0", got)
	}

	// unhide the file
	if err := bucket.Reveal(ctx, smallFileName); err != nil {
		t.Fatal(err)
	}

	// count see the object again
	got, err = countObjects(bucket.List(ctx))
	if err != nil {
		t.Error(err)
	}
	if got != 1 {
		t.Fatalf("got %d objects, wanted 1", got)
	}
}

func TestCopyLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	source, sourceSHA1, err := writeFile(ctx, bucket, "copy-source", 1024, 1e8)
	if err != nil {
		t.Fatal(err)
	}
	destination, err := bucket.Copy(ctx, source.ID(), "copy-destination")
	if err != nil {
		t.Fatal(err)
	}
	if destination.ID() == "" || destination.ID() == source.ID() {
		t.Errorf("copy fileId = %q, want a new id different from the source %q", destination.ID(), source.ID())
	}
	attrs, err := destination.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Size != 1024 {
		t.Errorf("copied object size: got %d, want %d", attrs.Size, 1024)
	}
	if attrs.SHA1 != sourceSHA1 {
		t.Errorf("copied object SHA1: got %q, want source SHA1 %q", attrs.SHA1, sourceSHA1)
	}
	if err := readFile(ctx, destination, sourceSHA1, 1024, 1); err != nil {
		t.Error(err)
	}
}

func TestComposeLive(t *testing.T) {
	// Keep the standard helper's cleanup independent of the operation deadline.
	bucket, done := startLiveTest(context.Background(), t)
	defer done()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	source := bucket.Object("compose-source")
	writer := source.NewWriter(ctx)
	if _, err := writer.Write([]byte("[copied!]")); err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	uploaded := bytes.Repeat([]byte("x"), 5_000_000)
	object, err := bucket.Compose(ctx, "composed", []ComposePart{
		PartFromReader(bytes.NewReader(uploaded), 5_000_000),
		PartFromCopy(source.ID(), "bytes=1-7"),
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := object.NewReader(ctx)
	got, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read composed file: read=%v close=%v", readErr, closeErr)
	}
	want := append(bytes.Repeat([]byte("x"), 5_000_000), []byte("copied!")...)
	if len(got) != 5_000_007 || !bytes.Equal(got, want) {
		t.Fatalf("composed bytes differ: got %d bytes, want exactly 5000007 bytes with uploaded data followed by copied!", len(got))
	}
	attrs, err := object.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Size != 5_000_007 {
		t.Fatalf("composed size = %d, want 5000007", attrs.Size)
	}
}

type cancelReader struct {
	r    io.Reader
	n, l int
	c    func()
}

func (c *cancelReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	if c.n >= c.l {
		c.c()
	}
	return n, err
}

func TestResumeWriter(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	bucket, _ := startLiveTest(ctx, t)

	w := bucket.Object("foo").NewWriter(ctx)
	w.ChunkSize = 5e6
	r := &cancelReader{
		r: io.LimitReader(zReader{}, 15e6),
		l: 6e6,
		c: cancel,
	}
	if _, err := io.Copy(w, r); err != context.Canceled {
		t.Fatalf("io.Copy: wanted canceled context, got: %v", err)
	}

	ctx2 := context.Background()
	ctx2, cancel2 := context.WithTimeout(ctx2, 10*time.Minute)
	defer cancel2()
	bucket2, done := startLiveTest(ctx2, t)
	defer done()
	w2 := bucket2.Object("foo").NewWriter(ctx2)
	w2.ChunkSize = 5e6
	r2 := io.LimitReader(zReader{}, 15e6)
	h1 := sha1.New()
	tr := io.TeeReader(r2, h1)
	w2.Resume = true
	w2.ConcurrentUploads = 2
	if _, err := io.Copy(w2, tr); err != nil {
		t.Fatal(err)
	}
	if err := w2.Close(); err != nil {
		t.Fatal(err)
	}
	begSHA := fmt.Sprintf("%x", h1.Sum(nil))

	objR := bucket2.Object("foo").NewReader(ctx2)
	objR.ConcurrentDownloads = 3
	h2 := sha1.New()
	if _, err := io.Copy(h2, objR); err != nil {
		t.Fatal(err)
	}
	if err := objR.Close(); err != nil {
		t.Error(err)
	}
	endSHA := fmt.Sprintf("%x", h2.Sum(nil))
	if endSHA != begSHA {
		t.Errorf("got conflicting hashes: got %q, want %q", endSHA, begSHA)
	}
}

func TestResumeWriterWithoutExtantFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	r := io.LimitReader(zReader{}, 15e6)
	h := sha1.New()
	w := bucket.Object("foo").NewWriter(ctx)
	w.ChunkSize = 5e6
	w.Resume = true
	if _, err := io.Copy(w, io.TeeReader(r, h)); err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := readFile(ctx, bucket.Object("foo"), fmt.Sprintf("%x", h.Sum(nil)), 5e6, 1); err != nil {
		t.Fatal(err)
	}
}

func TestAttrs(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	attrlist := []*Attrs{
		{
			ContentType: "jpeg/stream",
			Info: map[string]string{
				"one": "a",
				"two": "b",
			},
		},
		{
			ContentType:  "application/MAGICFACE",
			LastModified: time.Unix(1464370149, 142000000),
			Info:         map[string]string{}, // can't be nil
		},
		{
			ContentType: "arbitrarystring",
			Info: map[string]string{
				"spaces":  "string with spaces",
				"unicode": "日本語",
				"special": "&/!@_.~",
			},
		},
	}

	table := []struct {
		name string
		size int64
	}{
		{
			name: "small",
			size: 1e3,
		},
		{
			name: "large",
			size: 5e6 + 4,
		},
	}

	for _, e := range table {
		for _, attrs := range attrlist {
			o := bucket.Object(e.name)
			w := o.NewWriter(ctx, WithAttrsOption(attrs))
			w.ChunkSize = 5e6
			if _, err := io.Copy(w, io.LimitReader(zReader{}, e.size)); err != nil {
				t.Error(err)
				continue
			}
			if err := w.Close(); err != nil {
				t.Error(err)
				continue
			}
			gotAttrs, err := bucket.Object(e.name).Attrs(ctx)
			if err != nil {
				t.Error(err)
				continue
			}
			if gotAttrs.ContentType != attrs.ContentType {
				t.Errorf("bad content-type for %s: got %q, want %q", e.name, gotAttrs.ContentType, attrs.ContentType)
			}
			if !reflect.DeepEqual(gotAttrs.Info, attrs.Info) {
				t.Errorf("bad info for %s: got %#v, want %#v", e.name, gotAttrs.Info, attrs.Info)
			}
			if !gotAttrs.LastModified.Equal(attrs.LastModified) {
				t.Errorf("bad lastmodified time for %s: got %v, want %v", e.name, gotAttrs.LastModified, attrs.LastModified)
			}
			if err := o.Delete(ctx); err != nil {
				t.Errorf("Object(%q).Delete: %v", e.name, err)
			}
		}
	}
}

func TestFileBufferLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	h := sha1.New()
	r := io.TeeReader(io.LimitReader(zReader{}, 1e6), h)
	w := bucket.Object("small").NewWriter(ctx)

	w.UseFileBuffer = true

	if _, err := io.CopyN(w, r, 1); err != nil {
		t.Fatalf("CopyN: %v", err)
	}
	wb, ok := w.w.(*fileBuffer)
	if !ok {
		t.Fatalf("writer isn't using file buffer: %T", w.w)
	}
	smallTmpName := wb.f.Name()

	if _, err := io.Copy(w, r); err != nil {
		t.Fatalf("creating small file: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("w.Close(): %v", err)
	}
	if err := readFile(ctx, bucket.Object("small"), fmt.Sprintf("%x", h.Sum(nil)), 1e6, 1); err != nil {
		t.Error(err)
	}

	if _, err := os.Stat(smallTmpName); !os.IsNotExist(err) {
		t.Errorf("tmp file exists (%s) or other error: %v", smallTmpName, err)
	}
}

func TestAuthTokLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	foo := "foo/bar"
	baz := "baz/bar"

	fw := bucket.Object(foo).NewWriter(ctx)
	io.Copy(fw, io.LimitReader(zReader{}, 1e5))
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}

	bw := bucket.Object(baz).NewWriter(ctx)
	io.Copy(bw, io.LimitReader(zReader{}, 1e5))
	if err := bw.Close(); err != nil {
		t.Fatal(err)
	}

	tok, err := bucket.AuthToken(ctx, "foo", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	furl := fmt.Sprintf("%s?Authorization=%s", bucket.Object(foo).URL(), tok)
	frsp, err := http.Get(furl)
	if err != nil {
		t.Fatal(err)
	}
	if frsp.StatusCode != 200 {
		t.Fatalf("%s: got %s, want 200", furl, frsp.Status)
	}
	burl := fmt.Sprintf("%s?Authorization=%s", bucket.Object(baz).URL(), tok)
	brsp, err := http.Get(burl)
	if err != nil {
		t.Fatal(err)
	}
	if brsp.StatusCode != 401 {
		t.Fatalf("%s: got %s, want 401", burl, brsp.Status)
	}
}

func TestObjAuthTokLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	table := []struct {
		obj  string
		d    time.Duration
		b2cd string
	}{
		{
			obj: "foo/bar",
			d:   time.Minute,
		},
		{
			obj:  "foo2/thing.pdf",
			d:    time.Minute,
			b2cd: "attachment",
		},
		{
			obj:  "foo2/thing.pdf",
			d:    time.Minute,
			b2cd: `attachment; filename="what.png"`,
		},
	}

	for _, e := range table {
		fw := bucket.Object(e.obj).NewWriter(ctx)
		io.Copy(fw, io.LimitReader(zReader{}, 1e5))
		if err := fw.Close(); err != nil {
			t.Fatal(err)
		}

		url, err := bucket.Object(e.obj).AuthURL(ctx, e.d, e.b2cd)
		if err != nil {
			t.Fatal(err)
		}

		blog.V(2).Info("downloading authorized object")
		frsp, err := http.Get(url.String())
		if err != nil {
			t.Fatalf("authorized download request failed (%T)", err)
		}
		if frsp.StatusCode != 200 {
			t.Fatalf("authorized download: got %s, want 200", frsp.Status)
		}
	}
}

func TestRangeReaderLive(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	buf := &bytes.Buffer{}
	io.Copy(buf, io.LimitReader(zReader{}, 3e6))
	rs := bytes.NewReader(buf.Bytes())

	w := bucket.Object("foobar").NewWriter(ctx)
	if _, err := io.Copy(w, rs); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	table := []struct {
		offset, length int64
		size           int64 // expected actual size
	}{
		{
			offset: 1e6 - 50,
			length: 1e6 + 50,
			size:   1e6 + 50,
		},
		{
			offset: 0,
			length: -1,
			size:   3e6,
		},
		{
			offset: 2e6,
			length: -1,
			size:   1e6,
		},
		{
			offset: 2e6,
			length: 2e6,
			size:   1e6,
		},
		{
			offset: 0,
			length: 4e6,
			size:   3e6,
		},
	}

	for _, e := range table {
		if _, err := rs.Seek(e.offset, 0); err != nil {
			t.Error(err)
			continue
		}
		hw := sha1.New()
		var lr io.Reader
		lr = rs
		if e.length >= 0 {
			lr = io.LimitReader(rs, e.length)
		}
		if _, err := io.Copy(hw, lr); err != nil {
			t.Error(err)
			continue
		}
		r := bucket.Object("foobar").NewRangeReader(ctx, e.offset, e.length)
		defer r.Close()
		hr := sha1.New()
		read, err := io.Copy(hr, r)
		if err != nil {
			t.Error(err)
			continue
		}
		if read != e.size {
			t.Errorf("NewRangeReader(_, %d, %d): read %d bytes, wanted %d bytes", e.offset, e.length, read, e.size)
		}
		got := fmt.Sprintf("%x", hr.Sum(nil))
		want := fmt.Sprintf("%x", hw.Sum(nil))
		if got != want {
			t.Errorf("NewRangeReader(_, %d, %d): got %q, want %q", e.offset, e.length, got, want)
		}
		if err, ok := r.Verify(); ok && err != nil {
			t.Errorf("NewRangeReader(_, %d, %d): %v", e.offset, e.length, err)
		}
	}
}

func TestListObjectsWithPrefix(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	foo := "foo/bar"
	baz := "baz/bar"

	fw := bucket.Object(foo).NewWriter(ctx)
	io.Copy(fw, io.LimitReader(zReader{}, 1e5))
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}

	bw := bucket.Object(baz).NewWriter(ctx)
	io.Copy(bw, io.LimitReader(zReader{}, 1e5))
	if err := bw.Close(); err != nil {
		t.Fatal(err)
	}

	table := []struct {
		opts []ListOption
	}{
		{
			opts: []ListOption{
				ListPrefix("baz/"),
			},
		},
		{
			opts: []ListOption{
				ListPrefix("baz/"),
				ListHidden(),
			},
		},
	}

	for _, entry := range table {
		iter := bucket.List(ctx, entry.opts...)
		var res []string
		for iter.Next() {
			o := iter.Object()
			attrs, err := o.Attrs(ctx)
			if err != nil {
				t.Errorf("(%v).Attrs: %v", o, err)
				continue
			}
			res = append(res, attrs.Name)
		}
		if iter.Err() != nil {
			t.Errorf("iter.Err(): %v", iter.Err())
		}
		want := []string{"baz/bar"}
		if !reflect.DeepEqual(res, want) {
			t.Errorf("got %v, want %v", res, want)
		}
	}
}

func compare(a, b *BucketAttrs) bool {
	if a == nil {
		a = &BucketAttrs{}
	}
	if b == nil {
		b = &BucketAttrs{}
	}

	if a.Type != b.Type && !((a.Type == "" && b.Type == Private) || (a.Type == Private && b.Type == "")) {
		return false
	}

	if !reflect.DeepEqual(a.Info, b.Info) && (len(a.Info) > 0 || len(b.Info) > 0) {
		return false
	}

	return reflect.DeepEqual(a.LifecycleRules, b.LifecycleRules)
}

func TestBucketClearCORSLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()
	rule := CORSRule{Name: "browser", AllowedOrigins: []string{"https://example.com"}, AllowedOperations: []string{"b2_download_file_by_name"}, MaxAgeSeconds: 3600}
	if err := bucket.Update(ctx, &BucketAttrs{CORSRules: []CORSRule{rule}}); err != nil {
		t.Fatal(err)
	}
	attrs, err := bucket.Attrs(ctx)
	if err != nil || len(attrs.CORSRules) != 1 || attrs.CORSRules[0].Name != "browser" {
		t.Fatalf("after setting CORS: attrs=%+v, err=%v; want browser rule", attrs, err)
	}
	if err := bucket.Update(ctx, &BucketAttrs{CORSRules: []CORSRule{}}); err != nil {
		t.Fatal(err)
	}
	attrs, err = bucket.Attrs(ctx)
	if err != nil || len(attrs.CORSRules) != 0 {
		t.Fatalf("after clearing CORS: attrs=%+v, err=%v; want no rules", attrs, err)
	}
}

func TestNewBucketDefaultRetentionLive(t *testing.T) {
	id, key := os.Getenv(apiID), os.Getenv(apiKey)
	if id == "" || key == "" {
		t.Skip("B2_APPLICATION_KEY_ID or B2_APPLICATION_KEY unset; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client, err := NewClient(ctx, id, key, endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := client.NewBucket(ctx, fmt.Sprintf("%s-default-retention-%s", id, uniq), &BucketAttrs{
		Type: Private, FileLockEnabled: true,
		DefaultRetention: &Retention{Mode: "governance", Period: &RetentionPeriod{Duration: 7, Unit: "days"}},
	})
	if bucket != nil {
		defer func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
			defer cleanupCancel()
			if err := bucket.Delete(cleanupCtx); err != nil {
				t.Errorf("delete scratch bucket: %v", err)
			}
		}()
	}
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := bucket.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.DefaultRetention == nil || attrs.DefaultRetention.Mode != "governance" || attrs.DefaultRetention.Period == nil || attrs.DefaultRetention.Period.Duration != 7 || attrs.DefaultRetention.Period.Unit != "days" {
		t.Fatalf("default retention = %+v, want governance for 7 days", attrs.DefaultRetention)
	}
}

func TestNewBucket(t *testing.T) {
	id := os.Getenv(apiID)
	key := os.Getenv(apiKey)
	if id == "" || key == "" {
		t.Skipf("B2_APPLICATION_KEY_ID or B2_APPLICATION_KEY unset; skipping integration tests")
	}
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	client, err := NewClient(ctx, id, key, endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}

	table := []struct {
		name  string
		attrs *BucketAttrs
	}{
		{
			name: "no-attrs",
		},
		{
			name: "only-rules",
			attrs: &BucketAttrs{
				LifecycleRules: []LifecycleRule{
					{
						Prefix:                 "whee/",
						DaysHiddenUntilDeleted: 30,
					},
					{
						Prefix:             "whoa/",
						DaysNewUntilHidden: 1,
					},
				},
			},
		},
		{
			name: "only-info",
			attrs: &BucketAttrs{
				Info: map[string]string{
					"this":  "that",
					"other": "thing",
				},
			},
		},
	}

	for _, ent := range table {
		bucket, err := client.NewBucket(ctx, id+"-"+ent.name, ent.attrs)
		if err != nil {
			t.Errorf("%s: NewBucket(%v): %v", ent.name, ent.attrs, err)
			continue
		}
		defer bucket.Delete(ctx)
		if bucket.ID() == "" {
			t.Errorf("%s: Bucket.ID() is empty after NewBucket", ent.name)
		}
		if got, want := bucket.Name(), id+"-"+ent.name; got != want {
			t.Errorf("%s: Bucket.Name() = %q, want %q", ent.name, got, want)
		}
		if err := bucket.Update(ctx, nil); err != nil {
			t.Errorf("%s: Update(ctx, nil): %v", ent.name, err)
			continue
		}
		attrs, err := bucket.Attrs(ctx)
		if err != nil {
			t.Errorf("%s: Attrs(ctx): %v", ent.name, err)
			continue
		}
		if !compare(attrs, ent.attrs) {
			t.Errorf("%s: attrs disagree: got %v, want %v", ent.name, attrs, ent.attrs)
		}
	}
}

func TestBucketDefaultEncryption(t *testing.T) {
	id := os.Getenv(apiID)
	key := os.Getenv(apiKey)
	if id == "" || key == "" {
		t.Skipf("B2_APPLICATION_KEY_ID or B2_APPLICATION_KEY unset; skipping integration tests")
	}
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	client, err := NewClient(ctx, id, key, endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}

	table := []struct {
		name  string
		attrs *BucketAttrs
	}{
		// Omission is covered by TestNewBucketDefaultEncryptionWire without
		// depending on this live account's default encryption policy.
		{name: "sse-explicit", attrs: &BucketAttrs{DefaultServerSideEncryption: SSEB2WithAES256()}},
	}
	for _, ent := range table {
		t.Run(ent.name, func(t *testing.T) {
			bucket, err := client.NewBucket(ctx, id+"-"+ent.name, ent.attrs)
			if err != nil {
				t.Fatalf("NewBucket(%v): %v", ent.attrs, err)
			}
			defer bucket.Delete(ctx)
			attrs, err := bucket.Attrs(ctx)
			if err != nil {
				t.Fatalf("Attrs: %v", err)
			}
			want := SSEB2WithAES256()
			if !reflect.DeepEqual(attrs.DefaultServerSideEncryption, want) {
				t.Errorf("Attrs().DefaultServerSideEncryption = %+v, want %+v", attrs.DefaultServerSideEncryption, want)
			}
		})
	}
}

func TestDuelingBuckets(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()
	bucket2, done2 := startLiveTest(ctx, t)
	defer done2()

	attrs, err := bucket.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attrs2, err := bucket2.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attrs.Info["food"] = "yum"
	if err := bucket.Update(ctx, attrs); err != nil {
		t.Fatal(err)
	}

	attrs2.Info["nails"] = "not"
	if err := bucket2.Update(ctx, attrs2); !IsUpdateConflict(err) {
		t.Fatalf("bucket.Update should have failed with IsUpdateConflict; instead failed with %v", err)
	}

	attrs2, err = bucket2.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attrs2.Info["nails"] = "not"
	if err := bucket2.Update(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := bucket2.Update(ctx, attrs2); err != nil {
		t.Fatal(err)
	}
}

func TestNotExist(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	if _, err := bucket.Object("not there").Attrs(ctx); !IsNotExist(err) {
		t.Errorf("IsNotExist() on nonexistent object returned false (%v)", err)
	}
}

func TestWriteEmpty(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	obj, sha, err := writeFile(ctx, bucket, smallFileName, 0, 1e8)
	if err != nil {
		t.Fatal(err)
	}
	if err := readFile(ctx, obj, sha, 1e6, 1); err != nil {
		t.Fatal(err)
	}
}

func TestAttrsNoRoundtrip(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	_, _, err := writeFile(ctx, bucket, smallFileName, 1e6+42, 1e8)
	if err != nil {
		t.Fatal(err)
	}

	iter := bucket.List(ctx)
	iter.Next()
	obj := iter.Object()

	var trips int
	for _, counts := range bucket.c.Status().table() {
		trips += counts[time.Minute.String()]
	}
	if trips == 0 {
		t.Fatalf("no requests recorded in the one-minute status window, but the List and write above must have made some")
	}
	attrs, err := obj.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Name != smallFileName {
		t.Errorf("got the wrong object: got %q, want %q", attrs.Name, smallFileName)
	}

	var newTrips int
	for _, counts := range bucket.c.Status().table() {
		newTrips += counts[time.Minute.String()]
	}
	if trips != newTrips {
		t.Errorf("Attrs() should not have caused any net traffic, but it did: old %d, new %d", trips, newTrips)
	}
}

/*func TestAttrsFewRoundtrips(t *testing.T) {
	rt := &rtCounter{rt: defaultTransport}
	defaultTransport = rt
	defer func() {
		defaultTransport = rt.rt
	}()

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	_, _, err := writeFile(ctx, bucket, smallFileName, 42, 1e8)
	if err != nil {
		t.Fatal(err)
	}

	o := bucket.Object(smallFileName)
	trips := rt.trips
	attrs, err := o.Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Name != smallFileName {
		t.Errorf("got the wrong object: got %q, want %q", attrs.Name, smallFileName)
	}

	if trips != rt.trips {
		t.Errorf("Attrs(): too many round trips, got %d, want 1", rt.trips-trips)
	}
}*/

func TestDeleteWithoutName(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	_, _, err := writeFile(ctx, bucket, smallFileName, 1e6+42, 1e8)
	if err != nil {
		t.Fatal(err)
	}

	if err := bucket.Object(smallFileName).Delete(ctx); err != nil {
		t.Fatal(err)
	}
	// Use a fresh handle so cached metadata cannot hide a failed deletion.
	if _, err := bucket.Object(smallFileName).Attrs(ctx); !IsNotExist(err) {
		t.Fatalf("Attrs after Delete: got %v, want not-exist", err)
	}
}

func TestZeroByteObject(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	bucket, done := startLiveTest(ctx, t)
	defer done()

	_, _, err := writeFile(ctx, bucket, smallFileName, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	attrs, err := bucket.Object(smallFileName).Attrs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Size != 0 {
		t.Fatalf("zero-byte object size: got %d, want 0", attrs.Size)
	}

	if err := bucket.Object(smallFileName).Delete(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestListHiddenDelimiterFolderBoundaryLive checks real B2 pagination across a
// virtual folder while preserving every version on either side of it.
func TestListHiddenDelimiterFolderBoundaryLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	for _, name := range []string{"a", "a", "dir/inside", "z", "z"} {
		w := bucket.Object(name).NewWriter(ctx)
		if _, err := io.WriteString(w, "test"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}

	iter := bucket.List(ctx, ListHidden(), ListDelimiter("/"), ListPageSize(1))
	var names []string
	ids := make(map[string]bool)
	for iter.Next() {
		obj := iter.Object()
		names = append(names, obj.Name())
		if id := obj.ID(); id == "" || ids[id] {
			t.Errorf("listed version %q has empty or duplicate ID %q", obj.Name(), id)
		} else {
			ids[id] = true
		}
	}
	if err := iter.Err(); err != nil {
		t.Fatal(err)
	}
	// ListHidden excludes the virtual folder entry, but returns both versions
	// of each top-level file on either side of it.
	if want := []string{"a", "a", "z", "z"}; !reflect.DeepEqual(names, want) {
		t.Errorf("version listing = %q, want %q", names, want)
	}
}

func TestListUnfinishedLargeFiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	w := bucket.Object(largeFileName).NewWriter(ctx)
	w.ChunkSize = 5e6
	defer func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := io.Copy(w, io.LimitReader(zReader{}, 6e6)); err != nil {
		t.Fatal(err)
	}
	iter := bucket.List(ctx, ListUnfinished())
	var names []string
	for iter.Next() {
		obj := iter.Object()
		names = append(names, obj.Name())
		// Regression for #333: the unfinished large file, built from B2's real
		// b2_list_unfinished_large_files response, must report Started and not Unknown.
		attrs, err := obj.Attrs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if attrs.Status != Started {
			t.Errorf("unfinished %q Attrs().Status = %v, want %v", obj.Name(), attrs.Status, Started)
		}
	}
	if err := iter.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{largeFileName}; !reflect.DeepEqual(names, want) {
		t.Errorf("ListUnfinishedLargeFiles: got %q, want %q", names, want)
	}
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{largeFileName, []string{largeFileName}},
		{largeFileName + "-nonmatching", nil},
	} {
		iter := bucket.List(ctx, ListUnfinished(), ListPrefix(tc.prefix))
		var got []string
		for iter.Next() {
			got = append(got, iter.Object().Name())
		}
		if err := iter.Err(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ListUnfinished with prefix %q: got %q, want %q", tc.prefix, got, tc.want)
		}
	}
}

func TestReauthPreservesOptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	if err := bucket.r.reauthorizeAccount(ctx); err != nil {
		t.Fatalf("reauthorizeAccount: %v", err)
	}
	// The wire twin checks transport, endpoint, user agent and test-mode
	// options; here verify the refreshed client can still access live B2.
	refreshed, err := bucket.c.Bucket(ctx, bucket.Name())
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ID() != bucket.ID() {
		t.Errorf("bucket after reauth: got ID %q, want %q", refreshed.ID(), bucket.ID())
	}
}

func TestVerifyReader(t *testing.T) {
	ctx := context.Background()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	table := []struct {
		name     string
		fakeSHA  string
		size     int64
		off, len int64
		valid    bool
	}{
		{
			name:  "first",
			size:  100,
			off:   0,
			len:   -1,
			valid: true,
		},
		{
			name:  "second",
			size:  100,
			off:   0,
			len:   100,
			valid: true,
		},
		{
			name:  "third",
			size:  100,
			off:   0,
			len:   99,
			valid: false,
		},
		{
			name:  "fourth",
			size:  5e6 + 100,
			off:   0,
			len:   -1,
			valid: false,
		},
		{
			name:    "fifth",
			size:    5e6 + 100,
			off:     0,
			len:     -1,
			fakeSHA: "fbc815f2d6518858dec83ccb46263875fc894d88",
			valid:   true,
		},
	}

	for _, e := range table {
		o := bucket.Object(e.name)
		var opts []WriterOption
		if e.fakeSHA != "" {
			opts = append(opts, WithAttrsOption(&Attrs{SHA1: e.fakeSHA}))
		}
		w := o.NewWriter(ctx, opts...)
		w.ChunkSize = 5e6
		if _, err := io.Copy(w, io.LimitReader(zReader{}, e.size)); err != nil {
			t.Error(err)
			continue
		}
		if err := w.Close(); err != nil {
			t.Error(err)
			continue
		}
		r := o.NewRangeReader(ctx, e.off, e.len)
		if _, err := io.Copy(ioutil.Discard, r); err != nil {
			t.Error(err)
		}
		err, ok := r.Verify()
		if ok != e.valid {
			t.Errorf("%s: bad validity: got %v, want %v", e.name, ok, e.valid)
		}
		if e.valid && err != nil {
			t.Errorf("%s does not verify: %v", e.name, err)
		}
	}
}

func TestListBucketsWithKey(t *testing.T) {
	ctx := context.Background()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	key, err := bucket.CreateKey(ctx, "testKey", Capabilities("listBuckets"))
	if err != nil {
		t.Fatal(err)
	}
	if !key.Expires().IsZero() {
		t.Errorf("key.Expires() = %v, want zero time for a key without an expiration", key.Expires())
	}
	defer func() {
		if err := key.Delete(ctx); err != nil {
			t.Error(err)
		}
	}()

	client, err := NewClient(ctx, key.ID(), key.Secret(), endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Bucket(ctx, bucket.Name()); err != nil {
		t.Fatal(err)
	}
}

func TestListBucketContentsWithKey(t *testing.T) {
	// Keep the standard helper's cleanup independent of the operation deadline.
	bucket, done := startLiveTest(context.Background(), t)
	defer done()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	for _, path := range []string{"foo/bar", "foo/baz", "foo", "bar", "baz"} {
		if _, _, err := writeFile(ctx, bucket, path, 1, 1e8); err != nil {
			t.Fatal(err)
		}
	}

	key, err := bucket.CreateKey(ctx, "testKey", Capabilities("listBuckets", "listFiles"), Prefix("foo/"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		if err := key.Delete(cleanupCtx); err != nil {
			t.Error(err)
		}
	}()
	client, err := NewClient(ctx, key.ID(), key.Secret(), endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	obucket, err := client.Bucket(ctx, bucket.Name())
	if err != nil {
		t.Fatal(err)
	}
	iter := obucket.List(ctx)
	var got []string
	for iter.Next() {
		got = append(got, iter.Object().Name())
	}
	if iter.Err() != nil {
		t.Fatal(iter.Err())
	}
	want := []string{"foo/bar", "foo/baz"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("error listing objects with restricted key: got %v, want %v", got, want)
	}
	iter2 := obucket.List(ctx, ListHidden())
	for iter2.Next() {
	}
	if iter2.Err() != nil {
		t.Error(iter2.Err())
	}

	// Listing outside the key's allowed prefix returns 401 unauthorized,
	// which must fail immediately (Punt) without reauthorization.
	reqCtx, reqCancel := context.WithTimeout(ctx, time.Minute)
	defer reqCancel()
	iter3 := obucket.List(reqCtx, ListPrefix("bar"))
	if iter3.Next() {
		t.Error("expected listing outside key prefix to fail, but got an object")
	}
	if err := iter3.Err(); err == nil {
		t.Error("listing outside key prefix succeeded, want 401 unauthorized")
	} else {
		if got := base.Action(err); got != base.Punt {
			t.Errorf("listing outside key prefix: base.Action(%v) = %v, want Punt", err, got)
		}
		if status, code, _ := base.MsgCode(err); status != http.StatusUnauthorized || code != "unauthorized" {
			t.Errorf("listing outside key prefix: status=%d code=%q (%v), want 401 unauthorized", status, code, err)
		}
	}
}

// TestMultiBucketKeyListsAllowedBuckets exercises the v4-only feature live:
// mint a Multi-Bucket key over two buckets, authorize with it (v4 only), and
// list within each. A misparsed allowed scope would surface as a 401 here.
func TestMultiBucketKeyListsAllowedBuckets(t *testing.T) {
	ctx := context.Background()
	bucket1, done := startLiveTest(ctx, t)
	defer done()
	client := bucket1.c

	id := os.Getenv(apiID)
	bucket2, err := client.NewBucket(ctx, fmt.Sprintf("%s-%s-mb-%s", id, bucketName, uniq), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		iter := bucket2.List(ctx, ListHidden())
		for iter.Next() {
			if err := iter.Object().Delete(ctx); err != nil {
				t.Error(err)
			}
		}
		if err := iter.Err(); err != nil && !IsNotExist(err) {
			t.Error(err)
		}
		if err := bucket2.Delete(ctx); err != nil && !IsNotExist(err) {
			t.Error(err)
		}
	}()

	if _, _, err := writeFile(ctx, bucket1, "a", 1e5, 1e8); err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeFile(ctx, bucket2, "b", 1e5, 1e8); err != nil {
		t.Fatal(err)
	}

	key, err := client.CreateKey(ctx, "multiBucketKey",
		Capabilities("listBuckets", "listFiles", "readFiles"),
		BucketIDs(bucket1.b.id(), bucket2.b.id()))
	if err != nil {
		t.Fatalf("CreateKey(BucketIDs): %v", err)
	}
	defer func() {
		if err := key.Delete(ctx); err != nil {
			t.Error(err)
		}
	}()

	// Authorizing with a multi-bucket key only works against v4.
	mbClient, err := NewClient(ctx, key.ID(), key.Secret(), endpointOpts()...)
	if err != nil {
		t.Fatalf("NewClient with multi-bucket key: %v", err)
	}

	// An unfiltered b2_list_buckets is rejected for restricted keys, so this
	// exercises the per-bucket fan-out.
	listed, err := mbClient.ListBuckets(ctx)
	if err != nil {
		t.Fatalf("ListBuckets via multi-bucket key: %v", err)
	}
	got := map[string]bool{}
	for _, b := range listed {
		got[b.Name()] = true
	}
	want := map[string]bool{bucket1.Name(): true, bucket2.Name(): true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListBuckets via multi-bucket key = %v, want %v", got, want)
	}

	for _, b := range []*Bucket{bucket1, bucket2} {
		ob, err := mbClient.Bucket(ctx, b.Name())
		if err != nil {
			t.Fatalf("Bucket(%s) via multi-bucket key: %v", b.Name(), err)
		}
		iter := ob.List(ctx)
		var n int
		for iter.Next() {
			n++
		}
		if err := iter.Err(); err != nil {
			t.Errorf("list %s via multi-bucket key: %v", b.Name(), err)
		}
		if n == 0 {
			t.Errorf("list %s via multi-bucket key: got 0 objects, want >= 1", b.Name())
		}
	}
}

func TestCreateDeleteKey(t *testing.T) {
	ctx := context.Background()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	table := []struct {
		d      time.Duration
		e      time.Time
		bucket bool
		cap    []string
		pfx    string
	}{
		{
			cap: []string{"deleteKeys"},
		},
		{
			d:   time.Minute,
			cap: []string{"deleteKeys"},
			pfx: "prefox",
		},
		{
			e:      time.Now().Add(time.Minute), // <shrug emojis>
			cap:    []string{"writeFiles", "listFiles"},
			bucket: true,
		},
		{
			d:      time.Minute,
			cap:    []string{"writeFiles", "listFiles"},
			pfx:    "prefox",
			bucket: true,
		},
	}

	for _, e := range table {
		var opts []KeyOption
		opts = append(opts, Capabilities(e.cap...))
		if e.d != 0 {
			opts = append(opts, Lifetime(e.d))
		}
		if !e.e.IsZero() {
			opts = append(opts, Deadline(e.e))
		}
		var key *Key
		if e.bucket {
			opts = append(opts, Prefix(e.pfx))
			bkey, err := bucket.CreateKey(ctx, "whee", opts...)
			if err != nil {
				t.Errorf("Bucket.CreateKey(%v, %v): %v", bucket.Name(), e, err)
				continue
			}
			key = bkey
		} else {
			gkey, err := bucket.c.CreateKey(ctx, "whee", opts...)
			if err != nil {
				t.Errorf("Client.CreateKey(%v): %v", e, err)
				continue
			}
			key = gkey
		}
		if err := key.Delete(ctx); err != nil {
			t.Errorf("key.Delete(): %v", err)
		}
	}
}

func TestKeyRestrictionAccessors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	key, err := bucket.CreateKey(ctx, "key-restrictions-"+uniq, Capabilities("listFiles"), Prefix("live-227/"))
	if err != nil {
		t.Fatalf("Bucket.CreateKey: %v", err)
	}
	if !key.Expires().IsZero() {
		t.Errorf("key.Expires() = %v, want zero time for a key without an expiration", key.Expires())
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := key.Delete(cleanupCtx); err != nil {
			t.Errorf("key.Delete: %v", err)
		}
	}()

	assertKeyRestrictions(t, key, []string{bucket.ID()}, "live-227/")

	var listed *Key
	var cursor string
	for {
		keys, next, err := bucket.c.ListKeys(ctx, 100, cursor)
		if err != nil && err != io.EOF {
			t.Fatalf("ListKeys: %v", err)
		}
		for _, candidate := range keys {
			if candidate.ID() == key.ID() {
				listed = candidate
				break
			}
		}
		if listed != nil || err == io.EOF {
			break
		}
		cursor = next
	}
	if listed == nil {
		t.Fatalf("ListKeys did not return key %q", key.ID())
	}
	if !listed.Expires().IsZero() {
		t.Errorf("listed.Expires() = %v, want zero time for a key without an expiration", listed.Expires())
	}
	assertKeyRestrictions(t, listed, []string{bucket.ID()}, "live-227/")
}

func TestListKeys(t *testing.T) {
	ctx := context.Background()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	n := 10 // less than 16 to avoid "b2_create_key: 429: 15 calls per PT10S allowed for: API_CREATE_KEY_CALLED"

	for i := 0; i < n; i++ {
		key, err := bucket.CreateKey(ctx, fmt.Sprintf("%d-list-key-test", i), Capabilities("listBuckets"))
		if err != nil {
			t.Fatalf("CreateKey(%d): %v", i, err)
		}
		//noinspection GoDeferInLoop
		defer key.Delete(ctx)
	}

	var got []string
	var cur string
	for {
		ks, c, err := bucket.c.ListKeys(ctx, 10, cur)
		if err != nil && err != io.EOF {
			t.Fatalf("ListKeys(): %v", err)
		}
		for _, k := range ks {
			if strings.HasSuffix(k.Name(), "list-key-test") {
				got = append(got, k.Name())
			}
		}
		cur = c
		if err == io.EOF {
			break
		}
	}
	if len(got) != n {
		t.Errorf("ListKeys(): got %d, want %d: %v", len(got), n, got)
	}
}

func TestEmptyObject(t *testing.T) {
	ctx := context.Background()
	bucket, done := startLiveTest(ctx, t)
	defer done()

	obj := bucket.Object("empty")
	w := obj.NewWriter(ctx)
	if _, err := w.Write([]byte{}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	attrs, err := obj.Attrs(ctx)
	if err != nil {
		t.Fatalf("Attrs: %v", err)
	}
	if attrs.Size != 0 {
		t.Fatalf("Unexpected object size: got %d, want 0", attrs.Size)
	}
}

type object struct {
	o   *Object
	err error
}

func countObjects(iter *ObjectIterator) (int, error) {
	var got int
	for iter.Next() {
		got++
	}
	return got, iter.Err()
}

var defaultTransport = http.DefaultTransport

type eofTripper struct {
	rt http.RoundTripper
	t  *testing.T
}

func (et eofTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := et.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &eofReadCloser{rc: resp.Body, t: et.t}
	return resp, nil
}

type eofReadCloser struct {
	rc  io.ReadCloser
	eof bool
	t   *testing.T
}

func (eof *eofReadCloser) Read(p []byte) (int, error) {
	n, err := eof.rc.Read(p)
	if err == io.EOF {
		eof.eof = true
	}
	return n, err
}

func (eof *eofReadCloser) Close() error {
	if !eof.eof {
		eof.t.Error("http body closed with bytes unread")
	}
	return eof.rc.Close()
}

// Checks that close is called.
type ccTripper struct {
	t     *testing.T
	rt    http.RoundTripper
	trips int64
}

func (cc *ccTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := cc.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	atomic.AddInt64(&cc.trips, 1)
	resp.Body = &ccRC{ReadCloser: resp.Body, c: &cc.trips}
	return resp, err
}

func (cc *ccTripper) done() {
	if cc.trips != 0 {
		cc.t.Errorf("failed to close %d HTTP bodies", cc.trips)
	}
}

type ccRC struct {
	io.ReadCloser
	c *int64
}

func (cc *ccRC) Close() error {
	atomic.AddInt64(cc.c, -1)
	return cc.ReadCloser.Close()
}

var uniq string

func init() {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	uniq = hex.EncodeToString(b)
}

func startLiveTest(ctx context.Context, t *testing.T) (*Bucket, func()) {
	id := os.Getenv(apiID)
	key := os.Getenv(apiKey)
	if id == "" || key == "" {
		t.Skipf("B2_APPLICATION_KEY_ID or B2_APPLICATION_KEY unset; skipping integration tests")
		return nil, nil
	}
	ccport := &ccTripper{rt: defaultTransport, t: t}
	tport := eofTripper{rt: ccport, t: t}
	errport := transport.WithFailures(tport, transport.FailureRate(.25), transport.MatchPathSubstring("/b2_get_upload_url"), transport.Response(503))
	client, err := NewClient(ctx, id, key, append([]ClientOption{FailSomeUploads(), ExpireSomeAuthTokens(), Transport(errport), UserAgent("b2-test"), UserAgent("integration-test")}, endpointOpts()...)...)
	if err != nil {
		t.Fatal(err)
		return nil, nil
	}
	bucket, err := client.NewBucket(ctx, fmt.Sprintf("%s-%s-%s", id, bucketName, uniq), nil)
	if err != nil {
		t.Fatal(err)
		return nil, nil
	}
	f := func() {
		defer ccport.done()
		iter := bucket.List(ctx, ListHidden())
		for iter.Next() {
			if err := iter.Object().Delete(ctx); err != nil {
				t.Error(err)
			}
		}
		if err := iter.Err(); err != nil && !IsNotExist(err) {
			t.Errorf("%#v", err)
		}
		iter = bucket.List(ctx, ListUnfinished())
		for iter.Next() {
			if err := iter.Object().Cancel(ctx); err != nil {
				t.Error(err)
			}
		}
		if err := iter.Err(); err != nil && !IsNotExist(err) {
			t.Errorf("%#v", err)
		}
		if err := bucket.Delete(ctx); err != nil && !IsNotExist(err) {
			t.Error(err)
		}
	}
	return bucket, f
}

// TestReplicationDestinationPartialUpdateLive verifies that a metadata-only
// update needs no replication-write capability and preserves the destination.
func TestReplicationDestinationPartialUpdateLive(t *testing.T) {
	id, secret := os.Getenv(apiID), os.Getenv(apiKey)
	if id == "" || secret == "" {
		t.Skip("B2_APPLICATION_KEY_ID or B2_APPLICATION_KEY unset; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client, err := NewClient(ctx, id, secret, endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	var buckets []*Bucket
	var keys []*Key
	// This test creates two buckets and three scoped keys. Cleanup must still
	// work after the operation context expires or a setup step fails.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, bucket := range buckets {
			if err := bucket.Delete(cleanupCtx); err != nil {
				t.Errorf("cleanup replication bucket: %v", err)
			}
		}
		for _, key := range keys {
			if err := key.Delete(cleanupCtx); err != nil {
				t.Errorf("cleanup replication key: %v", err)
			}
		}
	})
	for _, role := range []string{"source", "destination"} {
		bucket, err := client.NewBucket(ctx, "blazer-repl-"+role+"-"+uniq, &BucketAttrs{Type: Private})
		if err != nil {
			t.Fatal(err)
		}
		buckets = append(buckets, bucket)
	}
	source, destination := buckets[0], buckets[1]
	for _, entry := range []struct {
		bucket *Bucket
		name   string
		caps   []string
	}{
		{source, "source", []string{"readFiles", "readFileLegalHolds", "readFileRetentions"}},
		{destination, "destination", []string{"writeFiles", "writeFileLegalHolds", "writeFileRetentions", "deleteFiles"}},
		// Cached SSE settings are still resent by unrelated updates (#108).
		// Allow that write here to isolate the missing replication-write capability.
		{destination, "metadata", []string{"listBuckets", "writeBuckets", "readBucketReplications", "writeBucketEncryption"}},
	} {
		key, err := entry.bucket.CreateKey(ctx, "blazer-repl-"+entry.name+"-"+uniq, Capabilities(entry.caps...), Lifetime(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	want := map[string]string{keys[0].ID(): keys[1].ID()}
	if err := destination.Update(ctx, &BucketAttrs{ReplicationConfig: &ReplicationConfiguration{
		AsReplicationDestination: &AsReplicationDestination{SourceToDestinationKeyMapping: want},
	}}); err != nil {
		t.Fatal(err)
	}
	limited, err := NewClient(ctx, keys[2].ID(), keys[2].Secret(), endpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := limited.Bucket(ctx, destination.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"first", "second"} {
		if err := dst.Update(ctx, &BucketAttrs{Info: map[string]string{"metadata": value}}); err != nil {
			t.Fatalf("metadata update without replication-write capability: %v", err)
		}
		attrs, err := destination.Attrs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if attrs.Info["metadata"] != value {
			t.Errorf("metadata = %q, want %q", attrs.Info["metadata"], value)
		}
		if attrs.ReplicationConfig == nil || attrs.ReplicationConfig.AsReplicationDestination == nil ||
			!reflect.DeepEqual(attrs.ReplicationConfig.AsReplicationDestination.SourceToDestinationKeyMapping, want) {
			t.Fatal("metadata-only update did not preserve the destination key mapping")
		}
	}
	// Bypass high-level validation to pin why nil/empty maps are unsupported:
	// the current wire encoder omits them, and B2 requires the mapping field.
	// This checks field presence, not whether B2 accepts a present empty object.
	raw, err := base.AuthorizeAccount(ctx, id, secret, authEndpointOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := raw.ListBuckets(ctx, destination.Name())
	if err != nil || len(listed) != 1 {
		t.Fatalf("list destination for mapping contract: buckets=%d error=%v", len(listed), err)
	}
	for _, mapping := range []map[string]string{nil, {}} {
		listed[0].ReplicationConfiguration = &b2types.ReplicationConfiguration{
			AsReplicationDestination: &b2types.AsReplicationDestination{SourceToDestinationKeyMapping: mapping},
		}
		_, err := listed[0].Update(ctx)
		status, code, message := base.MsgCode(err)
		if status != http.StatusBadRequest || code != "bad_request" || !strings.Contains(message, "sourceToDestinationKeyMapping") {
			t.Errorf("missing mapping field error = %v, want 400 bad_request naming sourceToDestinationKeyMapping", err)
		}
		attrs, err := destination.Attrs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if attrs.ReplicationConfig == nil || attrs.ReplicationConfig.AsReplicationDestination == nil ||
			!reflect.DeepEqual(attrs.ReplicationConfig.AsReplicationDestination.SourceToDestinationKeyMapping, want) {
			t.Fatal("B2 changed the destination mapping after rejecting an omitted required field")
		}
	}
	listed, err = raw.ListBuckets(ctx, source.Name())
	if err != nil || len(listed) != 1 {
		t.Fatalf("list source for mapping contract: buckets=%d error=%v", len(listed), err)
	}
	for _, mapping := range []map[string]string{nil, {}} {
		listed[0].ReplicationConfiguration = &b2types.ReplicationConfiguration{
			AsReplicationSource: &b2types.AsReplicationSource{
				KeyID: keys[0].ID(), ReplicationRules: []b2types.ReplicationRules{{
					DestinationBucketID: destination.ID(), FileNamePrefix: "demo/" + uniq + "/",
					IsEnabled: true, Priority: 128, ReplicationRuleName: "mapping-contract",
				}},
			},
			AsReplicationDestination: &b2types.AsReplicationDestination{SourceToDestinationKeyMapping: mapping},
		}
		_, err := listed[0].Update(ctx)
		status, code, message := base.MsgCode(err)
		if status != http.StatusBadRequest || code != "bad_request" || !strings.Contains(message, "sourceToDestinationKeyMapping") {
			t.Errorf("source plus omitted mapping field error = %v, want 400 bad_request naming sourceToDestinationKeyMapping", err)
		}
		attrs, err := source.Attrs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if attrs.ReplicationConfig != nil {
			t.Fatal("B2 changed source replication after rejecting an omitted required mapping field")
		}
	}
}

// TestResumeShorterSourceLive checks that a shorter source cannot publish an
// older upload's trailing parts. The unfinished upload remains available.
func TestResumeShorterSourceLive(t *testing.T) {
	bucket, done := startLiveTest(context.Background(), t)
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const name = "resume-shorter-source"
	part := bytes.Repeat([]byte("r"), 5_000_000)
	digest := fmt.Sprintf("%x", sha1.Sum(part))
	large, err := bucket.b.startLargeFile(ctx, name, "application/octet-stream", nil, nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	url, err := large.getUploadPartURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// startLiveTest enables FailSomeUploads testmode, so B2 rejects some uploads
	// with a 503. The high-level writer retries those; this raw setup path has no
	// retry layer, so retry here with a fresh part URL before giving up.
	for number := 1; number <= 5; number++ {
		var perr error
		for attempt := 0; attempt < 8; attempt++ {
			if _, perr = url.uploadPart(ctx, newResetter(part), digest, len(part), number); perr == nil {
				break
			}
			if url, err = large.getUploadPartURL(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if perr != nil {
			t.Fatalf("upload part %d: %v", number, perr)
		}
	}
	iter := bucket.List(ctx, ListUnfinished(), ListPrefix(name))
	if !iter.Next() {
		t.Fatalf("unfinished upload missing: %v", iter.Err())
	}
	unfinishedID := iter.Object().ID()
	w := bucket.Object(name).NewWriter(ctx)
	w.Resume, w.ChunkSize, w.ConcurrentUploads = true, len(part), 2
	if _, err := w.ReadFrom(bytes.NewReader(bytes.Repeat(part, 3))); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err == nil || !strings.Contains(err.Error(), "source has fewer parts") {
		t.Fatalf("Close = %v, want shorter-source error", err)
	}
	iter = bucket.List(ctx, ListPrefix(name))
	if iter.Next() {
		t.Fatalf("shorter resume published object %q", iter.Object().Name())
	}
	if err := iter.Err(); err != nil {
		t.Fatal(err)
	}
	iter = bucket.List(ctx, ListUnfinished(), ListPrefix(name))
	if !iter.Next() {
		t.Fatalf("unfinished upload missing after rejection: %v", iter.Err())
	}
	if got := iter.Object().ID(); got != unfinishedID {
		t.Fatalf("unfinished ID = %q, want %q", got, unfinishedID)
	}
}
