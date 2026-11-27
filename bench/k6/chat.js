// Streams chat completions at a constant arrival rate, to the gateway or straight to the
// mock. Each VU is its own end user. Env: TARGET_URL, RATE (req/s), DURATION, APP_KEY,
// USER_PREFIX, OUT (summary JSON path).
import http from 'k6/http';
import { check } from 'k6';

const rate = Number(__ENV.RATE || 50);
const url = `${__ENV.TARGET_URL}/v1/chat/completions`;
const body = JSON.stringify({
  model: 'gpt-5.4-mini',
  messages: [{ role: 'user', content: 'Say hello in one short sentence.' }],
  stream: true,
  stream_options: { include_usage: true },
  max_completion_tokens: 16,
});

export const options = {
  scenarios: {
    chat: {
      executor: 'constant-arrival-rate',
      rate,
      timeUnit: '1s',
      duration: __ENV.DURATION || '30s',
      preAllocatedVUs: Math.max(20, Math.ceil(rate / 4)),
      maxVUs: Math.max(100, rate * 2),
    },
  },
  summaryTrendStats: ['min', 'med', 'avg', 'p(90)', 'p(99)', 'max', 'count'],
  thresholds: { 'http_req_duration{expected_response:true}': ['max>=0'] },
};

export default function () {
  const res = http.post(url, body, {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${__ENV.APP_KEY || 'bench-key'}`,
      'X-End-User-ID': `${__ENV.USER_PREFIX || 'bench'}-${__VU}`,
    },
    timeout: '30s',
  });
  check(res, {
    'status 200': (r) => r.status === 200,
    'stream finished': (r) => typeof r.body === 'string' && r.body.trimEnd().endsWith('data: [DONE]'),
  });
}

export function handleSummary(data) {
  const d = data.metrics.http_req_duration.values;
  const line = `rate=${rate}/s reqs=${d.count} failed=${data.metrics.http_req_failed.values.rate} p50=${d.med.toFixed(2)}ms p99=${d['p(99)'].toFixed(2)}ms dropped=${data.metrics.dropped_iterations ? data.metrics.dropped_iterations.values.count : 0}\n`;
  return { [__ENV.OUT]: JSON.stringify(data), stdout: line };
}
