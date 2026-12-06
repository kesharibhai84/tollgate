package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"

	"github.com/kesharibhai84/tollgate/internal/openai"
)

// requestError is a problem with the client's request. It is answered as-is
// (4xx) and the request never reaches a provider.
type requestError struct {
	status int
	msg    string
	param  string // the offending field, "" if none
	code   string // machine-readable code, "" if none
}

func (e *requestError) Error() string { return e.msg }

func badRequest(param, format string, args ...any) *requestError {
	return &requestError{status: http.StatusBadRequest, msg: fmt.Sprintf(format, args...), param: param}
}

// allowedFields are the request fields the gateway understands (decision 7).
// Anything else is rejected with 400 rather than silently ignored: a caller
// who sends "tools" and gets back plain text would hit a confusing bug far
// from its cause. A field is added here when the gateway supports it.
var allowedFields = []string{
	"model", "messages", "temperature", "top_p", "max_tokens",
	"max_completion_tokens", "stop", "stream", "stream_options", "user", "n",
}

var allowedRoles = []string{"system", "user", "assistant"}

// decodeChatRequest parses and validates a request body.
//
// The body is decoded twice: once into a map of raw fields, to find any field
// outside the allow-list and name it in error.param, and once into the typed
// struct. json.Decoder.DisallowUnknownFields would do it in one pass, but it
// reports the field only inside an error string, and parsing error strings
// breaks silently when the standard library rewords them.
func decodeChatRequest(body []byte) (*openai.ChatRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, badRequest("", "request body is not valid JSON: %v", err)
	}
	var unknown []string
	for name := range fields {
		if !slices.Contains(allowedFields, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown) // deterministic: the same request gets the same error
		return nil, badRequest(unknown[0], "unsupported parameter %q: this gateway does not support it", unknown[0])
	}

	var req openai.ChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return nil, badRequest(te.Field, "invalid type for %q: expected %s", te.Field, te.Type)
		}
		return nil, badRequest("", "invalid request body: %v", err)
	}
	if err := validate(&req); err != nil {
		return nil, err
	}
	return &req, nil
}

func validate(req *openai.ChatRequest) error {
	if req.Model == "" {
		return badRequest("model", "missing required parameter: 'model'")
	}
	if len(req.Messages) == 0 {
		return badRequest("messages", "'messages' must contain at least one message")
	}
	for i, m := range req.Messages {
		if !slices.Contains(allowedRoles, m.Role) {
			return badRequest(fmt.Sprintf("messages[%d].role", i),
				"invalid role %q: must be one of system, user, assistant", m.Role)
		}
	}
	if req.N != nil && *req.N != 1 {
		return badRequest("n", "only n=1 is supported")
	}
	return nil
}
