package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClearWriteDeadlineExtendsStreamingThroughLoggingMiddleware(t *testing.T) {
	handler := RequestLoggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setStreamHeaders(w)
		clearWriteDeadline(w)
		if _, err := fmt.Fprint(w, ": analyst connected\n\n"); err != nil {
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(250 * time.Millisecond)
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))

	srv := httptest.NewUnstartedServer(handler)
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/stream")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading stream failed: %v", err)
	}
	got := string(body)
	if !strings.Contains(got, ": analyst connected") || !strings.Contains(got, "data: [DONE]") {
		t.Errorf("stream body = %q, want comment and terminal frame despite 100ms WriteTimeout", got)
	}
}

type failingResponseWriter struct {
	err error
}

func (f *failingResponseWriter) Header() http.Header       { return http.Header{} }
func (f *failingResponseWriter) WriteHeader(int)           {}
func (f *failingResponseWriter) Write([]byte) (int, error) { return 0, f.err }
func (f *failingResponseWriter) Flush()                    {}

func TestSSEStreamWriteFailureMarksFailedAndNotifiesOnce(t *testing.T) {
	fw := &failingResponseWriter{err: errors.New("write: broken pipe")}
	var calls int
	var reported error
	var stream *sseStream
	stream = newSSEStream(fw, fw, func(err error) {
		calls++
		reported = err
	})

	stream.comment("analyst connected")
	if !stream.failed() {
		t.Fatal("expected stream to be marked failed after write error")
	}
	if calls != 1 || reported == nil {
		t.Fatalf("onFail calls = %d, err = %v, want exactly one notification with error", calls, reported)
	}
	if err := stream.frame(sseDeltaFrame{Delta: "x"}); !errors.Is(err, errStreamWrite) {
		t.Errorf("frame after failure = %v, want errStreamWrite", err)
	}
	if err := stream.raw("data: [DONE]\n\n"); !errors.Is(err, errStreamWrite) {
		t.Errorf("raw after failure = %v, want errStreamWrite", err)
	}
	if calls != 1 {
		t.Errorf("onFail calls = %d after subsequent writes, want 1", calls)
	}
	stream.close()
}
