"""Smoke test: the official OpenAI Python SDK, pointed at Tollgate.

Run the mock and the gateway first:
    go run ./cmd/mockllm &
    go run ./cmd/gateway &
then:
    pip install openai
    python examples/python/sdk_smoke.py

It checks one completion, and that the gateway's error responses turn into
the SDK's own exception types (so existing OpenAI error handling works
unchanged). The API key is a placeholder: Stage 1 has no authentication.
"""

import os
import sys

import openai

client = openai.OpenAI(
    base_url=os.environ.get("TOLLGATE_URL", "http://localhost:8080/v1"),
    api_key="placeholder",
    max_retries=0,  # we are testing the gateway's answers, not SDK retries
)

failures = 0


def check(name, ok, detail=""):
    global failures
    print(("PASS " if ok else "FAIL ") + name + (f": {detail}" if detail else ""))
    failures += 0 if ok else 1


resp = client.chat.completions.create(
    model="mock-model",
    messages=[{"role": "user", "content": "hello from the python sdk"}],
)
check("completion", resp.choices[0].message.content.startswith("mock reply to:"),
      repr(resp.choices[0].message.content))
check("usage", resp.usage is not None and resp.usage.total_tokens > 0, repr(resp.usage))

try:
    client.chat.completions.create(model="no-such-model", messages=[{"role": "user", "content": "hi"}])
    check("unknown model -> NotFoundError", False, "no exception")
except openai.NotFoundError as e:
    check("unknown model -> NotFoundError", e.code == "model_not_found", f"code={e.code}")

try:
    client.chat.completions.create(model="mock-model", messages=[{"role": "user", "content": "hi"}], n=2)
    check("n=2 -> BadRequestError", False, "no exception")
except openai.BadRequestError as e:
    check("n=2 -> BadRequestError", e.param == "n", f"param={e.param}")

sys.exit(1 if failures else 0)
