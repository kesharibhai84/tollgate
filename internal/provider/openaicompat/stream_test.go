package openaicompat_test

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
)

func streamFrom(t *testing.T, ctx context.Context, sc mockllm.Scenario) (provider.Stream, error) {
	t.Helper()
	mock := mockllm.New()
	mock.SetScenario(sc)
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	s, err := openaicompat.New("mock", srv.URL, "", srv.Client()).ChatStream(ctx, chatReq())
	if s != nil {
		t.Cleanup(func() { s.Close() })
	}
	return s, err
}

// drain reads until an error and returns the content received and that error.
func drain(s provider.Stream) (string, error) {
	var b strings.Builder
	for {
		c, err := s.Recv()
		if err != nil {
			return b.String(), err
		}
		for _, ch := range c.Choices {
			b.WriteString(ch.Delta.Content)
		}
	}
}

func wantKind(t *testing.T, err error, k provider.Kind) {
	t.Helper()
	var pErr *provider.Error
	if !errors.As(err, &pErr) || pErr.Kind != k {
		t.Fatalf("err = %v, want a %v *provider.Error", err, k)
	}
}

func TestStreamSuccess(t *testing.T) {
	s, err := streamFrom(t, t.Context(), mockllm.Scenario{})
	if err != nil {
		t.Fatal(err)
	}
	text, err := drain(s)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want io.EOF", err)
	}
	if text != "mock reply to: hi" {
		t.Errorf("content = %q", text)
	}
	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("Recv after the end = %v, want io.EOF again", err)
	}
}

func TestStreamErrorBeforeFirstChunk(t *testing.T) {
	_, err := streamFrom(t, t.Context(), mockllm.Scenario{Status: 429, RetryAfter: "3"})
	wantKind(t, err, provider.KindRateLimited)
}

func TestStreamDroppedMidwayIsTransient(t *testing.T) {
	s, err := streamFrom(t, t.Context(), mockllm.Scenario{FailAfterChunks: mockllm.Chunks(2)})
	if err != nil {
		t.Fatal(err)
	}
	text, err := drain(s)
	wantKind(t, err, provider.KindTransient)
	if text != "mock reply " {
		t.Errorf("content before the drop = %q, want the first 2 chunks", text)
	}
}

func TestStreamMalformedChunkIsTransient(t *testing.T) {
	s, err := streamFrom(t, t.Context(), mockllm.Scenario{MalformedAfterChunks: mockllm.Chunks(1)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = drain(s)
	wantKind(t, err, provider.KindTransient)
}

func TestStreamCancelledByCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s, err := streamFrom(t, ctx, mockllm.Scenario{HangAfterChunks: mockllm.Chunks(1)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); err != nil { // role chunk
		t.Fatal(err)
	}
	cancel()
	_, err = drain(s)
	var pErr *provider.Error
	if !errors.Is(err, context.Canceled) || errors.As(err, &pErr) {
		t.Fatalf("err = %v, want context.Canceled and no *provider.Error", err)
	}
}
