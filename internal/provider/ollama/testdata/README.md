Responses recorded from a local Ollama 0.40.21 (`llama3.2:1b`) on 2026-12-06,
with `curl localhost:11434/api/chat`. Kept verbatim so the adapter is tested
against what Ollama really sends.

- `stream_ok.ndjson`: `"stream":true`, `num_predict: 8`
- `chat_ok.json`: `"stream":false`, `num_predict: 5` (ends with `done_reason: "length"`)
- `error_404.json`: body of the `404` for an unknown model
