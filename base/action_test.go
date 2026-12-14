// Copyright 2026, the Blazer authors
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

package base

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type errorTransport struct{}

func (errorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection reset")
}

func TestActionConnectionFaultUpload(t *testing.T) {
	tests := []struct {
		name string
		err  b2err
		want ErrAction
	}{
		{
			name: "upload file",
			err:  b2err{method: "b2_upload_file", code: 0, retry: 1},
			want: AttemptNewUpload,
		},
		{
			name: "upload part",
			err:  b2err{method: "b2_upload_part", code: 0, retry: 1},
			want: AttemptNewUpload,
		},
		{
			name: "download",
			err:  b2err{method: "b2_download_file_by_name", retry: 1},
			want: Retry,
		},
		{
			name: "no method",
			err:  b2err{retry: 1},
			want: Retry,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := Action(test.err); got != test.want {
				t.Errorf("Action(%#v) = %v; want %v", test.err, got, test.want)
			}
		})
	}
}

func TestActionStatusMatrixForUploadsAndCopyParts(t *testing.T) {
	tests := []struct {
		name                 string
		code, retry          int
		wantUpload, wantCopy ErrAction
	}{
		{"bad request", http.StatusBadRequest, 0, Punt, Punt},
		{"unauthorized", http.StatusUnauthorized, 0, AttemptNewUpload, ReAuthenticate},
		{"forbidden", http.StatusForbidden, 0, Punt, Punt},
		{"request timeout", http.StatusRequestTimeout, 0, AttemptNewUpload, Retry},
		{"too many requests", http.StatusTooManyRequests, 0, Retry, Retry},
		{"internal server error", http.StatusInternalServerError, 0, AttemptNewUpload, Retry},
		{"bad gateway", http.StatusBadGateway, 0, AttemptNewUpload, Retry},
		{"service unavailable", http.StatusServiceUnavailable, 0, AttemptNewUpload, Retry},
		{"gateway timeout", http.StatusGatewayTimeout, 0, AttemptNewUpload, Retry},
		{"transport failure", 0, 1, AttemptNewUpload, Retry},
	}
	for _, tc := range tests {
		for _, method := range []struct {
			name, method string
			want         ErrAction
		}{
			{"upload", "b2_upload_part", tc.wantUpload},
			{"copy", "b2_copy_part", tc.wantCopy},
		} {
			t.Run(tc.name+"/"+method.name, func(t *testing.T) {
				err := b2err{method: method.method, code: tc.code, retry: tc.retry}
				if got := Action(err); got != method.want {
					t.Errorf("Action(%#v) = %v, want %v", err, got, method.want)
				}
			})
		}
	}
}

func TestActionUploadRetryStatusBoundaries(t *testing.T) {
	// https://www.backblaze.com/docs/cloud-storage-integration-checklist
	for _, tc := range []struct {
		status int
		want   ErrAction
	}{
		{499, Punt},
		{500, AttemptNewUpload},
		{599, AttemptNewUpload},
		{600, Punt},
	} {
		for _, method := range []string{"b2_upload_file", "b2_upload_part"} {
			t.Run(fmt.Sprintf("%s/%d", method, tc.status), func(t *testing.T) {
				if got := Action(b2err{method: method, code: tc.status, retry: 0}); got != tc.want {
					t.Errorf("Action(%s status %d without Retry-After) = %v, want %v", method, tc.status, got, tc.want)
				}
			})
		}
	}
}

func TestActionTransportFaultUpload(t *testing.T) {
	for _, method := range []string{"b2_upload_file", "b2_upload_part"} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "https://example.com/upload", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Blazer-Method", method)
			resp, err := makeNetRequest(req.Context(), req, errorTransport{})
			if resp != nil {
				t.Fatalf("makeNetRequest returned response on transport fault: %v", resp)
			}
			if got := Action(err); got != AttemptNewUpload {
				t.Errorf("Action(transport fault) = %v; want AttemptNewUpload", got)
			}
			if code, _ := Code(err); code != 0 {
				t.Errorf("Code(transport fault) = %d; want 0", code)
			}
		})
	}
}

func TestActionUploadRetryAfter(t *testing.T) {
	const retryAfter = 7
	for _, method := range []string{"b2_upload_file", "b2_upload_part"} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(method+"/"+http.StatusText(status), func(t *testing.T) {
				req, err := http.NewRequest(http.MethodPost, "https://example.com/upload", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Blazer-Method", method)
				resp := &http.Response{
					StatusCode: status,
					Header:     http.Header{"Retry-After": []string{"7"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":"retry","message":"try later"}`)),
					Request:    req,
				}
				err = mkErr(resp)
				if got := Action(err); got != Retry {
					t.Errorf("Action(%d with Retry-After) = %v; want Retry on same URL", status, got)
				}
				if got := Backoff(err); got != retryAfter*time.Second {
					t.Errorf("Backoff(%d with Retry-After) = %v; want %v", status, got, retryAfter*time.Second)
				}
				if code, _ := Code(err); code != status {
					t.Errorf("Code(%d response) = %d", status, code)
				}
			})
		}
	}
}

// Retryable transport faults retain the default budget and identify the method.
func TestTransportFaultOnRetryableMethodsKeepsRetryPolicy(t *testing.T) {
	for _, method := range []string{
		"b2_download_file_by_name", "b2_download_file_by_id", "b2_list_file_names",
		"b2_authorize_account", "b2_get_upload_url", "",
	} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "https://example.com/x", nil)
			if err != nil {
				t.Fatal(err)
			}
			if method != "" {
				req.Header.Set("X-Blazer-Method", method)
			}
			_, err = makeNetRequest(req.Context(), req, errorTransport{})
			if got := Action(err); got != Retry {
				t.Errorf("Action = %v, want Retry", got)
			}
			if got := MaxRetries(err); got != 5 {
				t.Errorf("MaxRetries = %d, want the default 5", got)
			}
			if got := MaxReuploads(err); got != 0 {
				t.Errorf("MaxReuploads = %d, want 0", got)
			}
			prefix := method
			if prefix == "" {
				prefix = "b2 error"
			}
			if got, want := err.Error(), prefix+": connection reset"; got != want {
				t.Errorf("message = %q, want %q", got, want)
			}
		})
	}
}

// An upload fault is classified by method, with a bounded reupload budget.
func TestUploadTransportFaultBudget(t *testing.T) {
	for _, method := range []string{"b2_upload_file", "b2_upload_part"} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "https://example.com/upload", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Blazer-Method", method)
			_, err = makeNetRequest(req.Context(), req, errorTransport{})
			if got := Action(err); got != AttemptNewUpload {
				t.Errorf("Action = %v, want AttemptNewUpload", got)
			}
			if got := MaxReuploads(err); got != 5 {
				t.Errorf("MaxReuploads = %d, want 5", got)
			}
			if got, want := err.Error(), method+": connection reset"; got != want {
				t.Errorf("message = %q, want %q", got, want)
			}
		})
	}
}

func TestAction401ByErrorCode(t *testing.T) {
	makeRespErr := func(t *testing.T, method string, status int, body string) error {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "https://example.invalid/b2api/v4/"+method, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Blazer-Method", method)
		return mkErr(&http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		})
	}

	nativeTests := []struct {
		name     string
		status   int
		body     string
		want     ErrAction
		wantCode string
		wantMsg  string
	}{
		{
			name:     "401 unauthorized",
			status:   http.StatusUnauthorized,
			body:     `{"status":401,"code":"unauthorized","message":"capability missing"}`,
			want:     Punt,
			wantCode: "unauthorized",
			wantMsg:  "capability missing",
		},
		{
			name:     "401 access_denied",
			status:   http.StatusUnauthorized,
			body:     `{"status":401,"code":"access_denied","message":"file is locked"}`,
			want:     Punt,
			wantCode: "access_denied",
			wantMsg:  "file is locked",
		},
		{
			name:     "403 access_denied",
			status:   http.StatusForbidden,
			body:     `{"status":403,"code":"access_denied","message":"file is locked"}`,
			want:     Punt,
			wantCode: "access_denied",
			wantMsg:  "file is locked",
		},
		{
			name:     "401 bad_auth_token",
			status:   http.StatusUnauthorized,
			body:     `{"status":401,"code":"bad_auth_token","message":"bad token"}`,
			want:     ReAuthenticate,
			wantCode: "bad_auth_token",
			wantMsg:  "bad token",
		},
		{
			name:     "401 expired_auth_token",
			status:   http.StatusUnauthorized,
			body:     `{"status":401,"code":"expired_auth_token","message":"expired"}`,
			want:     ReAuthenticate,
			wantCode: "expired_auth_token",
			wantMsg:  "expired",
		},
		{
			name:     "401 unknown code",
			status:   http.StatusUnauthorized,
			body:     `{"status":401,"code":"future_auth_error","message":"refresh"}`,
			want:     ReAuthenticate,
			wantCode: "future_auth_error",
			wantMsg:  "refresh",
		},
		{
			name:     "401 missing code",
			status:   http.StatusUnauthorized,
			body:     ``,
			want:     ReAuthenticate,
			wantCode: "",
			wantMsg:  "",
		},
	}

	for _, method := range []string{"b2_delete_file_version", "b2_list_file_names", "b2_list_buckets"} {
		for _, tc := range nativeTests {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				err := makeRespErr(t, method, tc.status, tc.body)
				if got := Action(err); got != tc.want {
					t.Errorf("Action(%v) = %v, want %v", err, got, tc.want)
				}
				status, code, msg := MsgCode(err)
				if status != tc.status || code != tc.wantCode || msg != tc.wantMsg {
					t.Errorf("MsgCode = (%d, %q, %q), want (%d, %q, %q)", status, code, msg, tc.status, tc.wantCode, tc.wantMsg)
				}
			})
		}
	}

	for _, code := range []string{"unauthorized", "access_denied", "bad_auth_token", "expired_auth_token", "unsupported", ""} {
		body := ""
		if code != "" {
			body = fmt.Sprintf(`{"status":401,"code":%q,"message":"denied"}`, code)
		}
		t.Run("b2_authorize_account/"+code, func(t *testing.T) {
			err := makeRespErr(t, "b2_authorize_account", http.StatusUnauthorized, body)
			if got := Action(err); got != Punt {
				t.Errorf("Action(%v) = %v, want Punt", err, got)
			}
		})
		for _, method := range []string{"b2_upload_file", "b2_upload_part"} {
			t.Run(method+"/"+code, func(t *testing.T) {
				err := makeRespErr(t, method, http.StatusUnauthorized, body)
				if got := Action(err); got != AttemptNewUpload {
					t.Errorf("Action(%v) = %v, want AttemptNewUpload", err, got)
				}
			})
		}
	}
}
