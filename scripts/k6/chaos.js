// Stage 3 metric: failover recovery time.
//
// Constant load on the gateway's "mock-model" (mock-jp first, then mock-eu,
// mock-us). At FLIP_AT the primary, mock-jp, is switched to FAULT:
//   errors: every request gets 500 at once
//   hang:   every request hangs until the caller gives up
// Run it through scripts/chaos/run.sh, which starts fresh mocks and the
// gateway, and analyses the per-request CSV.
import http from "k6/http";

const GATEWAY = __ENV.GATEWAY_URL || "http://127.0.0.1:8080";
const PRIMARY = __ENV.PRIMARY_URL || "http://127.0.0.1:8081";
const RATE = Number(__ENV.RATE || 100);
const DURATION = __ENV.DURATION || "60s";
const FLIP_AT = __ENV.FLIP_AT || "15s";
const FAULT = __ENV.FAULT || "errors";

export const options = {
  scenarios: {
    load: {
      executor: "constant-arrival-rate",
      rate: RATE, timeUnit: "1s", duration: DURATION,
      preAllocatedVUs: 400, maxVUs: 2000, exec: "load",
    },
    flip: { executor: "per-vu-iterations", vus: 1, iterations: 1, startTime: FLIP_AT, exec: "flip" },
  },
  summaryTrendStats: ["p(50)", "p(99)", "max", "count"],
};

const body = JSON.stringify({ model: "mock-model", messages: [{ role: "user", content: "chaos" }] });
const params = {
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${__ENV.TOLLGATE_KEY}` },
  timeout: "15s",
};

export function load() {
  http.post(`${GATEWAY}/v1/chat/completions`, body, params);
}

export function flip() {
  const scenario = FAULT === "hang" ? { hang: true } : { status: 500 };
  const r = http.put(`${PRIMARY}/admin/scenario`, JSON.stringify(scenario), { tags: { name: "FLIP" } });
  if (r.status !== 204) throw new Error(`flip failed: ${r.status}`);
}
