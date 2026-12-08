// Stage 5: what each kind of tenant sees while Redis is down.
//
// Three tenants, each at a constant rate, spread round-robin over three
// gateway instances that share one Redis:
//   limited: rate limit 20/s (burst 20), sent 40/s
//   budget:  monthly budget, sent 30/s
//   plain:   neither, sent 30/s
// scripts/chaos/redis_down.sh stops Redis mid-run and starts it again.
import http from "k6/http";
import exec from "k6/execution";

const GATEWAYS = (__ENV.GATEWAYS || "http://127.0.0.1:8080").split(",");
const DURATION = __ENV.DURATION || "40s";

function scenario(rate, tenant) {
  return {
    executor: "constant-arrival-rate", rate, timeUnit: "1s", duration: DURATION,
    preAllocatedVUs: 100, maxVUs: 500, exec: "load", env: { TENANT: tenant }, tags: { tenant },
  };
}

export const options = {
  scenarios: {
    limited: scenario(40, "limited"),
    budget: scenario(30, "budget"),
    plain: scenario(30, "plain"),
  },
  summaryTrendStats: ["p(50)", "p(99)", "max", "count"],
};

const body = JSON.stringify({ model: "mock-model", messages: [{ role: "user", content: "redis down" }] });
const keys = { limited: __ENV.KEY_LIMITED, budget: __ENV.KEY_BUDGET, plain: __ENV.KEY_PLAIN };

export function load() {
  const gw = GATEWAYS[exec.scenario.iterationInTest % GATEWAYS.length];
  http.post(`${gw}/v1/chat/completions`, body, {
    headers: { "Content-Type": "application/json", Authorization: `Bearer ${keys[__ENV.TENANT]}` },
    timeout: "10s",
  });
}
