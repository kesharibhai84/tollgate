"""Streaming smoke test: the official OpenAI Python SDK against Tollgate.

Run the mock and the gateway first (see sdk_smoke.py), then:
    python examples/python/stream_smoke.py

Checks that a stream arrives complete, and that a stream which fails after
the commit point (DESIGN.md 6.1) makes the SDK raise instead of returning a
truncated answer as if it were complete. It flips the mock's scenario via
its admin endpoint, and resets it at the end.
"""

import json
import os
import sys
import urllib.request

import openai

GATEWAY = os.environ.get("TOLLGATE_URL", "http://localhost:8080/v1")
MOCK = os.environ.get("TOLLGATE_MOCK_URL", "http://localhost:8081")

client = openai.OpenAI(base_url=GATEWAY, api_key="placeholder", max_retries=0)
failures = 0


def check(name, ok, detail=""):
    global failures
    print(("PASS " if ok else "FAIL ") + name + (f": {detail}" if detail else ""))
    failures += 0 if ok else 1


def set_scenario(scenario):
    req = urllib.request.Request(MOCK + "/admin/scenario", data=json.dumps(scenario).encode(), method="PUT")
    urllib.request.urlopen(req).close()


def stream_text():
    stream = client.chat.completions.create(
        model="mock-model", stream=True,
        messages=[{"role": "user", "content": "hello from the python sdk"}],
    )
    return "".join(c.choices[0].delta.content or "" for c in stream if c.choices)


try:
    set_scenario({})
    text = stream_text()
    check("complete stream", text == "mock reply to: hello from the python sdk", repr(text))

    set_scenario({"fail_after_chunks": 2})
    try:
        text = stream_text()
        check("error event raises", False, f"no exception; got truncated text {text!r}")
    except openai.APIError as e:
        check("error event raises", "interrupted" in str(e), f"{type(e).__name__}: {e}")
finally:
    set_scenario({})

sys.exit(1 if failures else 0)
