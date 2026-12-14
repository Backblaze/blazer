package b2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Backblaze/blazer/base"
	"github.com/Backblaze/blazer/internal/b2wiretest"
)

// This exercises the public client through real HTTP handling, including the
// request body, endpoint and token used before and after a simultaneous 401.
func TestConcurrent401ReauthorizationWire(t *testing.T) {
	const concurrent = 8
	type request struct {
		method, path, token, account string
	}
	var mu sync.Mutex
	var authCalls int
	var requests []request
	ready := make(chan struct{})
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/b2_authorize_account") {
			mu.Lock()
			authCalls++
			call := authCalls
			mu.Unlock()
			body := fmt.Sprintf(updateAuthJSON, server.URL)
			if call > 1 {
				body = strings.Replace(body, `"authorizationToken":"t"`, `"authorizationToken":"fresh"`, 1)
			}
			_, _ = fmt.Fprint(w, body)
			return
		}
		var body struct {
			AccountID string `json:"accountId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode list request: %v", err)
		}
		mu.Lock()
		requests = append(requests, request{r.Method, r.URL.Path, r.Header.Get("Authorization"), body.AccountID})
		count := len(requests)
		if count == concurrent {
			close(ready)
		}
		mu.Unlock()
		if count <= concurrent {
			select {
			case <-ready:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"status":401,"code":"expired_auth_token","message":"expired"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"buckets":[]}`)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := NewClient(ctx, "id", "secret", APIBase(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < concurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.ListBuckets(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if authCalls != 2 || len(requests) != 2*concurrent {
		t.Fatalf("authorize/list requests = %d/%d, want 2/%d", authCalls, len(requests), 2*concurrent)
	}
	for i, req := range requests {
		wantToken := "t"
		if i >= concurrent {
			wantToken = "fresh"
		}
		if req.method != http.MethodPost || req.path != "/b2api/v4/b2_list_buckets" || req.token != wantToken || req.account != "a" {
			t.Errorf("request %d = %+v, want POST list with account a and %q token", i, req, wantToken)
		}
	}
}

func TestReauth401NonRetryableCodesDoNotReauthorizeWire(t *testing.T) {
	errorCases := []struct {
		name    string
		status  int
		code    string
		message string
	}{
		{
			name:    "401_unauthorized",
			status:  http.StatusUnauthorized,
			code:    "unauthorized",
			message: "application key lacks required capability",
		},
		{
			name:    "401_access_denied",
			status:  http.StatusUnauthorized,
			code:    "access_denied",
			message: "file is protected by Object Lock",
		},
		{
			name:    "403_access_denied",
			status:  http.StatusForbidden,
			code:    "access_denied",
			message: "file is protected by Object Lock",
		},
	}

	type operation struct {
		name      string
		call      string
		run       func(t *testing.T, ctx context.Context, srv *b2wiretest.Server, bucket *Bucket, resp b2wiretest.Response) error
		checkWire func(t *testing.T, req b2wiretest.Request)
	}

	ops := []operation{
		{
			name: "b2_delete_file_version",
			call: "b2_delete_file_version",
			run: func(t *testing.T, ctx context.Context, srv *b2wiretest.Server, bucket *Bucket, resp b2wiretest.Response) error {
				t.Helper()
				srv.StrictReplySequence("b2_list_file_names", b2wiretest.Response{
					Body: `{"files":[{"fileId":"file-id-1","fileName":"locked.txt","action":"upload","contentLength":5,"contentSha1":"aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"}]}`,
				})
				iter := bucket.List(ctx)
				if !iter.Next() {
					t.Fatalf("expected listed object, err=%v", iter.Err())
				}
				obj := iter.Object()
				srv.Reply("b2_delete_file_version", resp.Status, resp.Body)
				return obj.Delete(ctx, BypassGovernance())
			},
			checkWire: func(t *testing.T, req b2wiretest.Request) {
				t.Helper()
				b2wiretest.AssertHeader(t, req, "Authorization", "test-token")
				b2wiretest.AssertJSON(t, req, "fileName", "locked.txt")
				b2wiretest.AssertJSON(t, req, "fileId", "file-id-1")
				b2wiretest.AssertJSON(t, req, "bypassGovernance", true)
			},
		},
		{
			name: "b2_list_file_names",
			call: "b2_list_file_names",
			run: func(t *testing.T, ctx context.Context, srv *b2wiretest.Server, bucket *Bucket, resp b2wiretest.Response) error {
				t.Helper()
				srv.Reply("b2_list_file_names", resp.Status, resp.Body)
				iter := bucket.List(ctx, ListPrefix("disallowed/"))
				if iter.Next() {
					t.Fatal("List returned an object on denied request")
				}
				return iter.Err()
			},
			checkWire: func(t *testing.T, req b2wiretest.Request) {
				t.Helper()
				b2wiretest.AssertHeader(t, req, "Authorization", "test-token")
				b2wiretest.AssertJSON(t, req, "bucketId", "bucket-id-1")
				b2wiretest.AssertJSON(t, req, "prefix", "disallowed/")
			},
		},
	}

	for _, op := range ops {
		for _, tc := range errorCases {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				srv := b2wiretest.New(t)
				srv.StrictReplySequence("b2_list_buckets", b2wiretest.Response{
					Body: `{"buckets":[{"bucketId":"bucket-id-1","bucketName":"test-bucket","bucketType":"allPrivate"}]}`,
				})

				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				client, err := NewClient(ctx, "id", "secret", APIBase(srv.URL()))
				if err != nil {
					t.Fatal(err)
				}
				bucket, err := client.Bucket(ctx, "test-bucket")
				if err != nil {
					t.Fatal(err)
				}

				body := fmt.Sprintf(`{"status":%d,"code":%q,"message":%q}`, tc.status, tc.code, tc.message)
				err = op.run(t, ctx, srv, bucket, b2wiretest.Response{Status: tc.status, Body: body})
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				if got := base.Action(err); got != base.Punt {
					t.Errorf("base.Action(%v) = %v, want Punt (must not be ReAuthenticate)", err, got)
				}
				status, code, msg := base.MsgCode(err)
				if status != tc.status || code != tc.code || msg != tc.message {
					t.Errorf("base.MsgCode = (%d, %q, %q), want (%d, %q, %q)", status, code, msg, tc.status, tc.code, tc.message)
				}
				if !strings.Contains(err.Error(), tc.message) {
					t.Errorf("err.Error() = %q, want message %q", err.Error(), tc.message)
				}
				if got := len(srv.Calls("b2_authorize_account")); got != 1 {
					t.Errorf("b2_authorize_account calls = %d, want 1 (no extra reauthorization)", got)
				}
				calls := srv.Calls(op.call)
				if len(calls) != 1 {
					t.Fatalf("%s calls = %d, want 1 (no replay)", op.call, len(calls))
				}
				op.checkWire(t, calls[0])
			})
		}
	}
}

func TestReauth401TokenAndUnknownCodesReauthorizeOnceWire(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "bad_auth_token",
			body: `{"status":401,"code":"bad_auth_token","message":"bad auth token"}`,
		},
		{
			name: "expired_auth_token",
			body: `{"status":401,"code":"expired_auth_token","message":"expired auth token"}`,
		},
		{
			name: "missing_code",
			body: ``,
		},
		{
			name: "unknown_code",
			body: `{"status":401,"code":"future_token_error","message":"token rejected"}`,
		},
	}

	for _, tc := range cases {
		for _, persist := range []bool{false, true} {
			mode := "recovers"
			if persist {
				mode = "replays_once_on_persistent_401"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				srv := b2wiretest.New(t)
				firstAuth := fmt.Sprintf(updateAuthJSON, srv.URL())
				secondAuth := strings.Replace(firstAuth, `"authorizationToken":"t"`, `"authorizationToken":"fresh"`, 1)
				srv.StrictReplySequence("b2_authorize_account",
					b2wiretest.Response{Body: firstAuth},
					b2wiretest.Response{Body: secondAuth},
				)
				srv.StrictReplySequence("b2_list_buckets", b2wiretest.Response{
					Body: `{"buckets":[{"bucketId":"bucket-id-1","bucketName":"test-bucket","bucketType":"allPrivate"}]}`,
				})
				srv.StrictReplySequence("b2_list_file_names", b2wiretest.Response{
					Body: `{"files":[{"fileId":"file-id-1","fileName":"file.txt","action":"upload","contentLength":5,"contentSha1":"aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"}]}`,
				})

				secondReply := b2wiretest.Response{Body: `{"fileId":"file-id-1","fileName":"file.txt"}`}
				if persist {
					secondReply = b2wiretest.Response{Status: http.StatusUnauthorized, Body: tc.body}
				}
				srv.StrictReplySequence("b2_delete_file_version",
					b2wiretest.Response{Status: http.StatusUnauthorized, Body: tc.body},
					secondReply,
				)

				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				client, err := NewClient(ctx, "id", "secret", APIBase(srv.URL()))
				if err != nil {
					t.Fatal(err)
				}
				bucket, err := client.Bucket(ctx, "test-bucket")
				if err != nil {
					t.Fatal(err)
				}
				iter := bucket.List(ctx)
				if !iter.Next() {
					t.Fatalf("expected listed object, err=%v", iter.Err())
				}
				obj := iter.Object()

				err = obj.Delete(ctx, BypassGovernance())
				if persist {
					if err == nil {
						t.Fatal("expected error on persistent 401, got nil")
					}
					if got := base.Action(err); got != base.ReAuthenticate {
						t.Errorf("base.Action(%v) = %v, want ReAuthenticate", err, got)
					}
				} else if err != nil {
					t.Fatalf("Delete failed after reauthorization: %v", err)
				}

				if got := len(srv.Calls("b2_authorize_account")); got != 2 {
					t.Errorf("b2_authorize_account calls = %d, want 2", got)
				}
				calls := srv.Calls("b2_delete_file_version")
				if len(calls) != 2 {
					t.Fatalf("b2_delete_file_version calls = %d, want 2", len(calls))
				}
				b2wiretest.AssertHeader(t, calls[0], "Authorization", "t")
				b2wiretest.AssertHeader(t, calls[1], "Authorization", "fresh")
				for _, call := range calls {
					b2wiretest.AssertJSON(t, call, "fileName", "file.txt")
					b2wiretest.AssertJSON(t, call, "fileId", "file-id-1")
					b2wiretest.AssertJSON(t, call, "bypassGovernance", true)
				}
			})
		}
	}
}
