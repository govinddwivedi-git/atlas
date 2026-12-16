// k6 script for the Atlas coordinator. Create queries.txt first: go run ./cmd/loadtest -dump-queries loadtest/queries.txt (it is derived from SciFact, so it is not committed).
// Original note: NOT RUN in this repository's history: k6
// was not installed on the development machine, so every load number in
// BENCHMARKS.md comes from cmd/loadtest (a Go open-loop generator) instead.
//
//   k6 run -e BASE=http://127.0.0.1:8080 loadtest/search.k6.js
//
// Constant-arrival-rate executor = open loop (like cmd/loadtest): requests start on
// schedule even if earlier ones are slow, so queueing shows up in the latency.
import http from 'k6/http';
import { check } from 'k6';

const BASE = __ENV.BASE || 'http://127.0.0.1:8080';
const QUERIES = open('./queries.txt').split('\n').filter((q) => q.length > 0);

export const options = {
  scenarios: {
    steady: {
      executor: 'constant-arrival-rate',
      rate: Number(__ENV.RATE || 300),
      timeUnit: '1s',
      duration: __ENV.DURATION || '30s',
      preAllocatedVUs: 100,
      maxVUs: 2000,
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.01'],
    http_req_duration: ['p(99)<250'],
  },
};

// Zipf-like popularity: squaring a uniform number favours early queries.
function pick() {
  const u = Math.random();
  return QUERIES[Math.floor(u * u * QUERIES.length)];
}

export default function () {
  const res = http.get(`${BASE}/search?k=10&q=${encodeURIComponent(pick())}`);
  check(res, { 'status 200': (r) => r.status === 200, 'has hits': (r) => r.json('hits').length > 0 });
}
