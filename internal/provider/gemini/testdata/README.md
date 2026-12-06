Responses recorded from the Gemini API (`v1beta`, free tier, personal key) on
2026-12-06 with curl, using synthetic prompts. Kept verbatim so the adapter is
tested against what Gemini really sends; CI never calls Google. The API key was
sent in the `x-goog-api-key` header and appears in none of these files.

- `stream_ok.sse`: `gemini-3.5-flash-lite:streamGenerateContent?alt=sse`,
  system instruction + "Count from 1 to 20.", `maxOutputTokens: 60`. Note: no
  `[DONE]` (the stream just ends), cumulative `usageMetadata` in every event,
  and a final event with an empty text part, a `thoughtSignature` and
  `finishReason: STOP`.
- `chat_ok.json`: `generateContent`, system instruction + "Name one primary
  color.", `maxOutputTokens: 40`.
- `chat_max_tokens.json`: `generateContent` with `maxOutputTokens: 3`. The
  model spent the budget before producing text: `content` is `{}` and
  `finishReason` is `MAX_TOKENS`.
- `error_404.json`: body of the `404` for a model name that doesn't exist.
