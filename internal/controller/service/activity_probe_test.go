package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const validStatus = `{"last_activity":"2026-11-05T10:00:00Z","started":"2026-11-05T09:00:00Z"}`

var oversizedStatus = `{"last_activity":"` + strings.Repeat("a", activityProbeMaxBodyBytes) + `"}`

func writeBody(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}
}

// writeChunkedBody flushes small pieces without a Content-Length, forcing chunked transfer encoding
func writeChunkedBody(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		flusher := w.(http.Flusher)
		for i := 0; i < len(body); i += 1024 {
			if _, err := io.WriteString(w, body[i:min(i+1024, len(body))]); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeGzipBody serves a gzip-encoded body, which the client transport decompresses transparently
func writeGzipBody(t *testing.T, body string) http.HandlerFunc {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	compressed := buf.Bytes()
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed)
	}
}

func waitForCancel(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func TestFetchLastActivityResponses(t *testing.T) {
	wantActivity := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	bodyAtCap := validStatus + strings.Repeat(" ", activityProbeMaxBodyBytes-len(validStatus))

	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{name: "valid", handler: writeBody(validStatus)},
		{name: "body exactly at cap", handler: writeBody(bodyAtCap)},
		{name: "valid chunked", handler: writeChunkedBody(validStatus)},
		{name: "valid gzip", handler: writeGzipBody(t, validStatus)},
		{name: "oversized", handler: writeBody(oversizedStatus), wantErr: "exceeds"},
		{name: "oversized chunked", handler: writeChunkedBody(oversizedStatus), wantErr: "exceeds"},
		{name: "oversized after gzip decompression", handler: writeGzipBody(t, oversizedStatus), wantErr: "exceeds"},
		{name: "malformed json", handler: writeBody(`{"last_activity":`), wantErr: "unexpected end of JSON input"},
		{name: "invalid timestamp", handler: writeBody(`{"last_activity":"yesterday"}`), wantErr: "cannot parse"},
		{name: "missing last_activity", handler: writeBody(`{"started":"2026-11-05T09:00:00Z"}`), wantErr: "cannot parse"},
		{
			name: "non-200 status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
			wantErr: "status: 500",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()

			got, err := fetchLastActivity(context.Background(), newActivityProbeClient(5*time.Second), server.URL)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !got.Equal(wantActivity) {
				t.Fatalf("expected %v, got %v", wantActivity, got)
			}
		})
	}
}

func TestFetchLastActivityTimeout(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "awaiting headers",
			handler: func(_ http.ResponseWriter, r *http.Request) {
				waitForCancel(r)
			},
		},
		{
			name: "reading body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"last_activity":"`)
				w.(http.Flusher).Flush()
				waitForCancel(r)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()

			_, err := fetchLastActivity(context.Background(), newActivityProbeClient(50*time.Millisecond), server.URL)
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Fatalf("expected timeout error, got %v", err)
			}
		})
	}
}

func TestFetchLastActivityDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, validStatus)
	}))
	defer target.Close()

	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer probe.Close()

	_, err := fetchLastActivity(context.Background(), newActivityProbeClient(5*time.Second), probe.URL)
	if err == nil || !strings.Contains(err.Error(), "status: 302") {
		t.Fatalf("expected redirect to be rejected, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("redirect target was fetched %d times", n)
	}
}
