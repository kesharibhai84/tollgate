// Streaming smoke test: the official OpenAI Node SDK against Tollgate.
//
// Run the mock and the gateway first, then:
//   cd examples/node && npm install && node stream_smoke.mjs
//
// Same checks as examples/python/stream_smoke.py: a complete stream, and an
// exception (not a truncated answer) when the stream fails after commit.
import OpenAI from "openai";

const GATEWAY = process.env.TOLLGATE_URL ?? "http://localhost:8080/v1";
const MOCK = process.env.TOLLGATE_MOCK_URL ?? "http://localhost:8081";

const client = new OpenAI({ baseURL: GATEWAY, apiKey: "placeholder", maxRetries: 0 });
let failures = 0;

function check(name, ok, detail = "") {
  console.log(`${ok ? "PASS" : "FAIL"} ${name}${detail ? `: ${detail}` : ""}`);
  if (!ok) failures++;
}

async function setScenario(scenario) {
  await fetch(`${MOCK}/admin/scenario`, { method: "PUT", body: JSON.stringify(scenario) });
}

async function streamText() {
  const stream = await client.chat.completions.create({
    model: "mock-model",
    stream: true,
    messages: [{ role: "user", content: "hello from the node sdk" }],
  });
  let text = "";
  for await (const chunk of stream) text += chunk.choices[0]?.delta?.content ?? "";
  return text;
}

try {
  await setScenario({});
  const text = await streamText();
  check("complete stream", text === "mock reply to: hello from the node sdk", JSON.stringify(text));

  await setScenario({ fail_after_chunks: 2 });
  try {
    const t = await streamText();
    check("error event raises", false, `no exception; got truncated text ${JSON.stringify(t)}`);
  } catch (e) {
    check("error event raises", e instanceof OpenAI.APIError && String(e.message).includes("interrupted"),
      `${e.constructor.name}: ${e.message}`);
  }
} finally {
  await setScenario({});
}
process.exit(failures ? 1 : 0);
