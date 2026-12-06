// Package sse reads Server-Sent Events, the framing used by OpenAI-style and
// Gemini streaming responses: "field: value" lines, with a blank line ending
// each event. Only the data field matters to the gateway.
package sse

import (
	"bufio"
	"bytes"
	"io"
)

// MaxLineBytes caps one line of the stream. A provider that sends a longer
// line gets bufio.ErrTooLong instead of growing our memory without bound.
const MaxLineBytes = 1 << 20

// Reader returns the data of one event at a time.
type Reader struct {
	sc *bufio.Scanner
}

// NewReader reads events from r.
func NewReader(r io.Reader) *Reader {
	sc := bufio.NewScanner(r) // ScanLines also strips a trailing \r (CRLF streams)
	sc.Buffer(make([]byte, 0, 4096), MaxLineBytes)
	return &Reader{sc: sc}
}

// Next returns the data of the next event, with several data lines joined by
// "\n". Comments (":" lines), other fields and events without data are
// skipped. It returns io.EOF at a clean end, and io.ErrUnexpectedEOF when the
// stream stops in the middle of an event (no blank line after its data).
func (r *Reader) Next() ([]byte, error) {
	var data []byte // freshly allocated: the scanner reuses its buffer
	has := false
	for r.sc.Scan() {
		line := r.sc.Bytes()
		switch {
		case len(line) == 0: // end of an event
			if has {
				return data, nil
			}
		case line[0] == ':': // comment, often used as a keep-alive
		default:
			field, value, _ := bytes.Cut(line, []byte(":"))
			if string(field) != "data" {
				continue
			}
			if has {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
			has = true
		}
	}
	if err := r.sc.Err(); err != nil {
		return nil, err
	}
	if has {
		return nil, io.ErrUnexpectedEOF
	}
	return nil, io.EOF
}
