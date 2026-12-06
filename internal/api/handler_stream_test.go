package api_test

import (
	"testing"
)

func TestStreamSuccess(t *testing.T) {
	env := newTestEnv(t, defaultConfig())

	events, err := readEvents(t, openStream(t, env.GatewayURL, streamBody("hello there")))

	requireCleanEnd(t, err)
	if text, _ := contentOf(events); text != "mock reply to: hello there" {
		t.Errorf("content = %q, want %q", text, "mock reply to: hello there")
	}
	if len(events) == 0 || !events[len(events)-1].isDone() {
		t.Errorf("last event is not [DONE]: %v", events)
	}
	first, ok := events[0].chunk()
	if !ok || len(first.Choices) == 0 || first.Choices[0].Delta.Role != "assistant" {
		t.Errorf("first event = %s, want a chunk with role assistant", events[0].Data)
	}
}
