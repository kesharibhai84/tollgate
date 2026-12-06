package exec_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/mockllm"
)

// The per-attempt timeout (DESIGN.md §6.1, rule 5) is what turns a provider
// that hangs into a failover instead of a request that waits out its whole
// deadline. It bounds only the wait for the first token.

func TestHungProviderFailsOverAfterAttemptTimeout(t *testing.T) {
	res := withRetries(testResilience(), 0)
	res.AttemptTimeout = 100 * time.Millisecond
	e := newEnv(t, res, "a", "b")
	e.mocks["a"].SetScenario(mockllm.Scenario{Hang: true})

	start := time.Now()
	err := e.chat(t) // 5s deadline
	took := time.Since(start)

	if err != nil {
		t.Fatalf("err = %v, want b's answer after a times out", err)
	}
	if took < 100*time.Millisecond || took > 400*time.Millisecond {
		t.Errorf("took %v, want about the 100ms attempt timeout", took)
	}
	if e.calls("b") != 1 {
		t.Errorf("b called %d times, want 1", e.calls("b"))
	}
	deadline := time.Now().Add(time.Second)
	for e.mocks["a"].Stats().Cancelled != 1 {
		if time.Now().After(deadline) {
			t.Fatal("a's hung call was never cancelled")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStreamFrozenBeforeFirstTokenFailsOver(t *testing.T) {
	res := withRetries(testResilience(), 0)
	res.AttemptTimeout = 100 * time.Millisecond
	e := newEnv(t, res, "a", "b")
	e.mocks["a"].SetScenario(mockllm.Scenario{HangAfterChunks: mockllm.Chunks(0)}) // role chunk, then nothing

	st, err := e.ex.Stream(context.Background(), req())
	if err != nil {
		t.Fatalf("Stream = %v, want b's stream", err)
	}
	defer st.Close()
	if text, err := drain(st); !errors.Is(err, io.EOF) || text != "mock reply to: hi" {
		t.Errorf("got %q, %v; want b's complete answer", text, err)
	}
}

// After commit the attempt timeout no longer applies: a stream slower than
// it, but flowing, arrives complete (only the API's idle timer judges it).
func TestAttemptTimeoutDoesNotCutACommittedStream(t *testing.T) {
	res := withRetries(testResilience(), 0)
	res.AttemptTimeout = 100 * time.Millisecond
	e := newEnv(t, res, "a")
	e.mocks["a"].SetScenario(mockllm.Scenario{ChunkDelayMS: 60}) // 4 chunks: ~240ms in total

	st, err := e.ex.Stream(context.Background(), req())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if text, err := drain(st); !errors.Is(err, io.EOF) || text != "mock reply to: hi" {
		t.Errorf("got %q, %v; want the complete answer", text, err)
	}
}
