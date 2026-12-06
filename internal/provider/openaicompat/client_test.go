package openaicompat_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
)

func chatReq() *openai.ChatRequest {
	return &openai.ChatRequest{Model: "m", Messages: []openai.Message{{Role: "user", Content: "hi"}}}
}

// TestErrorKinds checks the status → Kind table (DESIGN.md §5.1), including
// the rows the gateway-level failure tests don't reach.
func TestErrorKinds(t *testing.T) {
	cases := []struct {
		name     string
		scenario mockllm.Scenario
		want     provider.Kind
	}{
		{"500 is transient", mockllm.Scenario{Status: 500}, provider.KindTransient},
		{"503 is transient", mockllm.Scenario{Status: 503}, provider.KindTransient},
		{"429 is rate limited", mockllm.Scenario{Status: 429}, provider.KindRateLimited},
		{"401 is fatal", mockllm.Scenario{Status: 401}, provider.KindFatal},
		{"403 is fatal", mockllm.Scenario{Status: 403}, provider.KindFatal},
		{"400 is client", mockllm.Scenario{Status: 400}, provider.KindClient},
		{"invalid JSON is transient", mockllm.Scenario{RawBody: "{nope"}, provider.KindTransient},
		{"no choices is transient", mockllm.Scenario{RawBody: `{"choices":[]}`}, provider.KindTransient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockllm.New()
			mock.SetScenario(tc.scenario)
			srv := httptest.NewServer(mock)
			defer srv.Close()

			_, err := openaicompat.New("mock", srv.URL, "", srv.Client()).Chat(context.Background(), chatReq())

			var pErr *provider.Error
			if !errors.As(err, &pErr) {
				t.Fatalf("err = %v (%T), want *provider.Error", err, err)
			}
			if pErr.Kind != tc.want {
				t.Errorf("kind = %v, want %v", pErr.Kind, tc.want)
			}
		})
	}
}

func TestConnectionRefusedIsTransient(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens on url any more

	_, err := openaicompat.New("gone", url, "", &http.Client{}).Chat(context.Background(), chatReq())

	var pErr *provider.Error
	if !errors.As(err, &pErr) || pErr.Kind != provider.KindTransient {
		t.Fatalf("err = %v, want a transient *provider.Error", err)
	}
}

// Deadline and cancellation look alike on the wire but mean different things:
// our timeout is a provider failure (504), a departed client is not.
func TestDeadlineIsTimeoutButCancelIsNot(t *testing.T) {
	mock := mockllm.New()
	mock.SetScenario(mockllm.Scenario{Hang: true})
	srv := httptest.NewServer(mock)
	defer srv.Close()
	c := openaicompat.New("mock", srv.URL, "", srv.Client())

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := c.Chat(ctx, chatReq())
		var pErr *provider.Error
		if !errors.As(err, &pErr) || pErr.Kind != provider.KindTimeout {
			t.Fatalf("err = %v, want a timeout *provider.Error", err)
		}
	})
	t.Run("gateway timer, cancelled with a deadline cause", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		time.AfterFunc(50*time.Millisecond, func() {
			cancel(fmt.Errorf("stream idle timeout: %w", context.DeadlineExceeded))
		})
		_, err := c.Chat(ctx, chatReq())
		var pErr *provider.Error
		if !errors.As(err, &pErr) || pErr.Kind != provider.KindTimeout {
			t.Fatalf("err = %v, want a timeout *provider.Error", err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, err := c.Chat(ctx, chatReq())
		var pErr *provider.Error
		if !errors.Is(err, context.Canceled) || errors.As(err, &pErr) {
			t.Fatalf("err = %v, want context.Canceled and no *provider.Error", err)
		}
	})
}

func TestRetryAfterIsParsed(t *testing.T) {
	cases := []struct {
		header, name string
		want         time.Duration
	}{
		{"7", "seconds", 7 * time.Second},
		{time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat), "HTTP date", 30 * time.Second},
		{"soon", "invalid", 0},
		{"", "absent", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockllm.New()
			mock.SetScenario(mockllm.Scenario{Status: 429, RetryAfter: tc.header})
			srv := httptest.NewServer(mock)
			defer srv.Close()

			_, err := openaicompat.New("mock", srv.URL, "", srv.Client()).Chat(context.Background(), chatReq())

			var pErr *provider.Error
			if !errors.As(err, &pErr) {
				t.Fatalf("err = %v, want *provider.Error", err)
			}
			// An HTTP date has 1s resolution and time passes during the call,
			// so a date may come back up to 2s short; seconds must be exact.
			if got := pErr.RetryAfter; got > tc.want || got < tc.want-2*time.Second || (tc.want == 0 && got != 0) {
				t.Errorf("RetryAfter = %v, want about %v", pErr.RetryAfter, tc.want)
			}
		})
	}
}
