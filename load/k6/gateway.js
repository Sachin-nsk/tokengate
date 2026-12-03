// Load test for S1: gateway overhead p99 < 2 ms, measured against the fake upstream.
//
//   k6 run -e BASE_URL=http://localhost:8080 -e RATE=500 -e DURATION=60s load/k6/gateway.js
//
// The overhead itself is read from the gateway's own histogram
// (tokengate_gateway_overhead_seconds, total time minus upstream time) by
// load/overhead.py after the run; k6 checks correctness and end-to-end latency.
import http from "k6/http";
import { check } from "k6";

const BASE = __ENV.BASE_URL || "http://localhost:8080";
const KEY = __ENV.KEY || "tg-dev-loadtest";
const RATE = parseInt(__ENV.RATE || "500", 10);
const DURATION = __ENV.DURATION || "60s";

export const options = {
  discardResponseBodies: false,
  scenarios: {
    buffered: {
      executor: "constant-arrival-rate",
      rate: Math.round(RATE * 0.7),
      timeUnit: "1s",
      duration: DURATION,
      preAllocatedVUs: 200,
      maxVUs: 2000,
      exec: "buffered",
    },
    streamed: {
      executor: "constant-arrival-rate",
      rate: Math.round(RATE * 0.3),
      timeUnit: "1s",
      duration: DURATION,
      preAllocatedVUs: 100,
      maxVUs: 1000,
      exec: "streamed",
    },
  },
  thresholds: {
    http_req_failed: ["rate<0.001"],
    checks: ["rate>0.999"],
  },
};

const FEATURES = ["ticket-classifier", "rag-qa", "support-chat", "summarizer", "code-review"];
const SYSTEM = "You are a support assistant for an online store. ".repeat(60); // ~750 tokens

function body(stream) {
  const n = Math.floor(Math.random() * 1e6);
  return JSON.stringify({
    model: "claude-opus-5-5",
    max_tokens: 64,
    stream: stream,
    system: SYSTEM,
    messages: [{ role: "user", content: `ticket ${n}: where is my order?` }],
  });
}

function params() {
  return {
    headers: {
      "Content-Type": "application/json",
      "anthropic-version": "2023-06-01",
      "X-Tokengate-Key": KEY,
      "X-Tokengate-Feature": FEATURES[Math.floor(Math.random() * FEATURES.length)],
    },
    timeout: "30s",
  };
}

export function buffered() {
  const r = http.post(`${BASE}/v1/messages`, body(false), params());
  check(r, {
    "status 200": (res) => res.status === 200,
    "has usage": (res) => res.body.includes('"usage"'),
  });
}

export function streamed() {
  const r = http.post(`${BASE}/v1/messages`, body(true), params());
  check(r, {
    "status 200": (res) => res.status === 200,
    "stream complete": (res) => res.body.includes("message_stop"),
  });
}
