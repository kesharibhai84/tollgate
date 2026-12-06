package sse_test

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/kesharibhai84/tollgate/internal/sse"
)

func readAll(t *testing.T, stream string) ([]string, error) {
	t.Helper()
	r := sse.NewReader(strings.NewReader(stream))
	var got []string
	for {
		data, err := r.Next()
		if err != nil {
			return got, err
		}
		got = append(got, string(data))
	}
}

func TestEvents(t *testing.T) {
	cases := []struct {
		name, stream string
		want         []string
	}{
		{"two events", "data: a\n\ndata: b\n\n", []string{"a", "b"}},
		{"no space after colon", "data:a\n\n", []string{"a"}},
		{"CRLF line endings", "data: a\r\n\r\ndata: b\r\n\r\n", []string{"a", "b"}},
		{"multi-line data", "data: a\ndata: b\n\n", []string{"a\nb"}},
		{"comments and other fields skipped", ": keep-alive\nevent: x\nid: 1\ndata: a\n\n", []string{"a"}},
		{"event without data skipped", "event: ping\n\ndata: a\n\n", []string{"a"}},
		{"extra blank lines", "\n\ndata: a\n\n\n", []string{"a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readAll(t, tc.stream)
			if !errors.Is(err, io.EOF) {
				t.Fatalf("err = %v, want io.EOF", err)
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("events = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStreamCutMidEvent(t *testing.T) {
	got, err := readAll(t, "data: a\n\ndata: b")
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
	if len(got) != 1 || got[0] != "a" {
		t.Errorf("events before the cut = %q, want [a]", got)
	}
}

func TestLineTooLong(t *testing.T) {
	_, err := readAll(t, "data: "+strings.Repeat("x", sse.MaxLineBytes)+"\n\n")
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("err = %v, want bufio.ErrTooLong", err)
	}
}
