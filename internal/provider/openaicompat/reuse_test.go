package openaicompat_test

import (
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

	"github.com/kesharibhai84/tollgate/internal/provider/openaicompat"
)

// Connections to the provider must be reused. A response closed before it
// was read to the end can't go back to the pool, so each request would open
// a new TCP connection, and under load that exhausts local ports (found with
// k6 in Stage 2: about 4% of requests failed).
//
// The server delays the end of each response by 20ms, as a busy network can:
// the adapter has its answer before the response is over, and must still
// read to the end so the connection can be reused.
func TestConnectionsAreReused(t *testing.T) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}]}`+"\n")
		}
		_ = rc.Flush()
		time.Sleep(20 * time.Millisecond) // the end of the response arrives late
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	c := openaicompat.New("mock", srv.URL, "", srv.Client())

	for range 3 {
		if _, err := c.Chat(context.Background(), chatReq()); err != nil {
			t.Fatal(err)
		}
		s, err := c.ChatStream(context.Background(), chatReq())
		if err != nil {
			t.Fatal(err)
		}
		for err == nil {
			_, err = s.Recv()
		}
		if !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		s.Close()
	}

	if n := conns.Load(); n != 1 {
		t.Errorf("6 sequential requests opened %d connections, want 1", n)
	}
}
