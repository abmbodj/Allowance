// Runs VUS concurrent VUs for DURATION, each sending a request every 100ms, all as one end
// user of app edge, whose daily cap fits about twenty requests. bench/run.sh then checks
// Redis and the ledger. Env: TARGET_URL, EDGE_USER, VUS, DURATION, OUT.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter } from 'k6/metrics';

const admitted = new Counter('edge_admitted');
const refused = new Counter('edge_refused_day_cap');
const other = new Counter('edge_other');

const body = JSON.stringify({
  model: 'gpt-5.4-mini',
  messages: [{ role: 'user', content: 'Say hello in one short sentence.' }],
  stream: true,
  max_completion_tokens: 16,
});

export const options = {
  scenarios: {
    edge: {
      executor: 'constant-vus',
      vus: Number(__ENV.VUS || 100),
      duration: __ENV.DURATION || '10s',
    },
  },
  summaryTrendStats: ['min', 'med', 'p(99)', 'max', 'count'],
};

export default function () {
  const res = http.post(`${__ENV.TARGET_URL}/v1/chat/completions`, body, {
    headers: {
      'Content-Type': 'application/json',
      Authorization: 'Bearer edge-key',
      'X-End-User-ID': __ENV.EDGE_USER,
    },
    timeout: '30s',
  });
  if (res.status === 200 && res.body.trimEnd().endsWith('data: [DONE]')) {
    admitted.add(1);
  } else if (res.status === 429 && res.body.includes('daily_budget_exceeded')) {
    refused.add(1);
  } else {
    other.add(1);
  }
  check(res, { 'served or refused at the day cap': (r) => r.status === 200 || r.status === 429 });
  sleep(0.1);
}

export function handleSummary(data) {
  const n = (m) => (data.metrics[m] ? data.metrics[m].values.count : 0);
  const line = `admitted=${n('edge_admitted')} refused_day_cap=${n('edge_refused_day_cap')} other=${n('edge_other')}\n`;
  return { [__ENV.OUT]: JSON.stringify(data), stdout: line };
}
