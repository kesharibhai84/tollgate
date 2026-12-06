// Stage 2 metric: gateway-added time to first token (TTFT) for streams.
//
// The same streaming request goes to the mock directly (baseline) and
// through the gateway, one after the other. k6 reads the whole response, so
// TTFT is measured as time to first byte (http_req_waiting). That equals
// TTFT for the gateway, which sends nothing before the first content token
// (the commit point). The mock runs with no artificial delays, so its first
// byte and its first token leave together and the baseline is comparable.
//
//   make up                                    # Postgres, for API keys
//   go run ./cmd/mockllm -addr 127.0.0.1:8081 &  (and 8082, 8083)
//   go run ./cmd/gateway -config config/local.yaml &
//   TOLLGATE_KEY=$(go run ./cmd/gwctl key create -tenant local-dev) k6 run scripts/k6/ttft.js
import http from "k6/http";
import { check } from "k6";
import { Trend } from "k6/metrics";

const GATEWAY = __ENV.GATEWAY_URL || "http://127.0.0.1:8080";
const MOCK = __ENV.MOCK_URL || "http://127.0.0.1:8081";
const VUS = Number(__ENV.VUS || 10);
const DURATION = __ENV.DURATION || "30s";

const ttftDirect = new Trend("ttft_direct", true);
const ttftGateway = new Trend("ttft_gateway", true);

export const options = {
  scenarios: {
    direct: { executor: "constant-vus", vus: VUS, duration: DURATION, exec: "direct" },
    gateway: { executor: "constant-vus", vus: VUS, duration: DURATION, exec: "gateway", startTime: DURATION },
  },
  summaryTrendStats: ["p(50)", "p(90)", "p(99)", "max", "count"],
};

const body = JSON.stringify({
  model: "mock-model",
  stream: true,
  messages: [{ role: "user", content: "measure time to first token" }],
});
// The mock ignores the key; the gateway requires one (Stage 4).
const params = { headers: { "Content-Type": "application/json", Authorization: `Bearer ${__ENV.TOLLGATE_KEY}` } };

function run(url, trend) {
  const res = http.post(`${url}/v1/chat/completions`, body, params);
  check(res, {
    "status 200": (r) => r.status === 200,
    "ends with [DONE]": (r) => r.body.trimEnd().endsWith("data: [DONE]"),
  });
  trend.add(res.timings.waiting);
}

export function direct() { run(MOCK, ttftDirect); }
export function gateway() { run(GATEWAY, ttftGateway); }
