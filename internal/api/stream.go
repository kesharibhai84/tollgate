package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/kesharibhai84/tollgate/internal/openai"
	"github.com/kesharibhai84/tollgate/internal/provider"
)

// relayStream forwards a streaming completion to the client as SSE.
//
// STAGE 2 (in progress): this is the naive relay. It commits (sends 200) at
// the first chunk, and on an upstream error it just stops. The commit point,
// the error event and the idle timeout (DESIGN.md §6.1) are implemented after
// the failure tests in handler_stream_failure_test.go, so that those tests
// are seen to fail first.
func (s *Server) relayStream(ctx context.Context, w http.ResponseWriter, r *http.Request, p provider.Provider, req *openai.ChatRequest) {
	st, err := p.ChatStream(ctx, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer st.Close()

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	for {
		chunk, err := st.Recv()
		if errors.Is(err, io.EOF) {
			fmt.Fprint(w, "data: [DONE]\n\n")
			_ = rc.Flush()
			return
		}
		if err != nil {
			s.log.ErrorContext(ctx, "stream failed", "request_id", requestIDFrom(ctx), "err", err)
			return
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		_ = rc.Flush()
	}
}
