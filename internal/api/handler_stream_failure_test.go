package api_test

// Stage 2 failure tests: what the gateway does when a stream goes wrong.
// The rules come from DESIGN.md §6.1 (the commit point):
//   - before the first content token, a failure is a normal HTTP error;
//   - after it, the stream ends with one error event and no [DONE].

import (
	"net/http"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
	"github.com/kesharibhai84/tollgate/internal/openai"
)

const (
	errTypeUpstream     = "upstream_error"
	codeInterrupted     = "provider_stream_interrupted"
	codeStreamTimedOut  = "provider_stream_timeout"
	errorEventsExpected = 1
)

// errorBody parses the event as an error event: data: {"error":{...}}.
func (e event) errorBody() (openai.ErrorBody, bool) {
	var er struct {
		Error *openai.ErrorBody `json:"error"`
	}
	if !decodeJSON(e.Data, &er) || er.Error == nil || er.Error.Message == "" {
		return openai.ErrorBody{}, false
	}
	return *er.Error, true
}

// requireErrorEnding checks the end of a stream that failed after commit:
// exactly wantChunks content chunks, then one error event with the given
// code as the very last event, no [DONE], and a cleanly ended response (so
// SDKs read the error event instead of seeing a broken connection).
func requireErrorEnding(t *testing.T, events []event, err error, wantChunks int, wantCode string) {
	t.Helper()
	requireCleanEnd(t, err)
	if _, n := contentOf(events); n != wantChunks {
		t.Errorf("got %d content chunks, want exactly %d", n, wantChunks)
	}
	for _, e := range events {
		if e.isDone() {
			t.Errorf("stream contains [DONE]; a failed stream must not look complete")
		}
	}
	var errs int
	for _, e := range events {
		if _, ok := e.errorBody(); ok {
			errs++
		}
	}
	if errs != errorEventsExpected {
		t.Fatalf("got %d error events, want exactly 1; events: %v", errs, events)
	}
	last, ok := events[len(events)-1].errorBody()
	if !ok {
		t.Fatalf("last event is not the error event: %s", events[len(events)-1].Data)
	}
	if last.Type != errTypeUpstream || deref(last.Code) != wantCode {
		t.Errorf("error event type/code = %q/%q, want %q/%q", last.Type, deref(last.Code), errTypeUpstream, wantCode)
	}
}

// requireHTTPError checks that a stream request failed before commit: a real
// HTTP error status with a JSON body, and no event-stream headers.
func requireHTTPError(t *testing.T, resp *http.Response, wantStatus int) {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); ct == "text/event-stream" {
		t.Fatalf("got Content-Type text/event-stream (status %d); a failure before the first token must be a plain HTTP error", resp.StatusCode)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d", resp.StatusCode, wantStatus)
	}
	decodeError(t, readBody(t, resp))
}

// 1. The provider fails before sending anything: an ordinary HTTP error.
func TestStreamFailsBeforeAnyChunkReturnsHTTPError(t *testing.T) {
	cases := []struct {
		name     string
		scenario mockllm.Scenario
		want     int
	}{
		{"provider returns 500", mockllm.Scenario{Status: http.StatusInternalServerError}, http.StatusBadGateway},
		{"provider never answers", mockllm.Scenario{Hang: true}, http.StatusGatewayTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, defaultConfig())
			env.Mock.SetScenario(tc.scenario)

			requireHTTPError(t, openStream(t, env.GatewayURL, streamBody("hello")), tc.want)
		})
	}
}

// 2. The provider dies after 3 content chunks. The client already has a 200
// and 3 chunks, so it gets exactly those, then one error event, no [DONE].
func TestStreamFailsAfterChunksSendsErrorEvent(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	env.Mock.SetScenario(mockllm.Scenario{FailAfterChunks: mockllm.Chunks(3)})

	events, err := readEvents(t, openStream(t, env.GatewayURL, streamBody("hello there")))

	requireErrorEnding(t, events, err, 3, codeInterrupted)
}

// 3. The provider sends the role-only chunk, then fails. No content has
// reached the client, so this is still before commit: an HTTP error, not 200.
func TestStreamRoleChunkThenFailureIsBeforeCommit(t *testing.T) {
	cases := []struct {
		name     string
		scenario mockllm.Scenario
		want     int
	}{
		{"then dies", mockllm.Scenario{FailAfterChunks: mockllm.Chunks(0)}, http.StatusBadGateway},
		{"then freezes", mockllm.Scenario{HangAfterChunks: mockllm.Chunks(0)}, http.StatusGatewayTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, defaultConfig())
			env.Mock.SetScenario(tc.scenario)

			requireHTTPError(t, openStream(t, env.GatewayURL, streamBody("hello")), tc.want)
		})
	}
}

// 4. The provider freezes mid-stream. After StreamIdleTimeout of silence the
// gateway ends the stream with an error event, and abandons the upstream call.
func TestStreamIdleTimeoutSendsErrorEvent(t *testing.T) {
	cfg := defaultConfig()               // StreamIdleTimeout: 300ms
	cfg.RequestTimeout = 5 * time.Second // so only the idle timeout can end this stream
	env := newTestEnv(t, cfg)
	env.Mock.SetScenario(mockllm.Scenario{HangAfterChunks: mockllm.Chunks(2)})

	events, err := readEvents(t, openStream(t, env.GatewayURL, streamBody("hello there")))

	requireErrorEnding(t, events, err, 2, codeStreamTimedOut)
	// Measured from the last content chunk to the error event: not before
	// the idle timeout, and not much after it (same 300ms margin as Stage 1).
	lastChunk := events[len(events)-2].At
	gap := events[len(events)-1].At.Sub(lastChunk)
	const margin = 300 * time.Millisecond
	if gap < cfg.StreamIdleTimeout || gap > cfg.StreamIdleTimeout+margin {
		t.Errorf("error event came %v after the last chunk, want between %v and %v",
			gap, cfg.StreamIdleTimeout, cfg.StreamIdleTimeout+margin)
	}
	eventually(t, time.Second, func() bool { return env.Mock.Stats().Cancelled == 1 },
		"the mock should see its request cancelled once the gateway gives up")
}

// 5. The client hangs up mid-stream. The gateway must stop the upstream call
// at once, not keep paying for tokens nobody will read.
//
// X = 250ms. On loopback the hang-up reaches the mock in a few milliseconds;
// 250ms leaves room for a slow CI machine, while the mock is frozen and both
// gateway timeouts are 5s, so nothing but the hang-up can explain a
// cancellation inside 250ms.
func TestStreamClientDisconnectCancelsUpstream(t *testing.T) {
	cfg := defaultConfig()
	cfg.RequestTimeout = 5 * time.Second
	cfg.StreamIdleTimeout = 5 * time.Second
	env := newTestEnv(t, cfg)
	env.Mock.SetScenario(mockllm.Scenario{HangAfterChunks: mockllm.Chunks(2)})

	resp := openStream(t, env.GatewayURL, streamBody("hello there"))
	r := newEventReader(t, resp)
	for got := 0; got < 2; {
		e := r.next()
		if c, ok := e.chunk(); ok && c.HasContent() {
			got++
		}
	}
	resp.Body.Close() // the client hangs up

	eventually(t, 250*time.Millisecond, func() bool { return env.Mock.Stats().Cancelled == 1 },
		"the mock should see its request cancelled within 250ms of the client hanging up")
}

// 6. The provider sends a chunk that isn't JSON. The client gets an error
// event, the gateway doesn't panic, and no goroutine is left behind (checked
// for the whole package by goleak in TestMain).
func TestStreamMalformedChunkSendsErrorEvent(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	env.Mock.SetScenario(mockllm.Scenario{MalformedAfterChunks: mockllm.Chunks(2)})

	events, err := readEvents(t, openStream(t, env.GatewayURL, streamBody("hello there")))

	requireErrorEnding(t, events, err, 2, codeInterrupted)
}

// 7. A long answer that keeps flowing outlives RequestTimeout (decision 12):
// after commit only silence ends a stream, so it must arrive complete.
// 13 chunks, 60ms apart, take about 780ms: longer than the 500ms
// RequestTimeout, but no gap comes near the 300ms idle timeout.
func TestStreamLongerThanRequestTimeoutCompletes(t *testing.T) {
	env := newTestEnv(t, defaultConfig())
	env.Mock.SetScenario(mockllm.Scenario{ChunkDelayMS: 60})

	start := time.Now()
	events, err := readEvents(t, openStream(t, env.GatewayURL, streamBody("a b c d e f g h i j")))

	requireCleanEnd(t, err)
	if text, _ := contentOf(events); text != "mock reply to: a b c d e f g h i j" {
		t.Errorf("content = %q, want the complete answer", text)
	}
	if len(events) == 0 || !events[len(events)-1].isDone() {
		t.Errorf("stream did not end with [DONE]")
	}
	if took := time.Since(start); took < defaultConfig().RequestTimeout {
		t.Fatalf("stream took %v; the test only means something if it outlasts RequestTimeout", took)
	}
}
