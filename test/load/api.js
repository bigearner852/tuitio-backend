import http from 'k6/http';
import { check, sleep } from 'k6';

const baseURL = __ENV.BASE_URL || 'http://localhost:8080';

export const options = {
  scenarios: {
    sustained: {
      executor: 'constant-arrival-rate',
      exec: 'sustained',
      rate: Number(__ENV.SUSTAINED_RPS || 20),
      timeUnit: '1s',
      duration: __ENV.DURATION || '2m',
      preAllocatedVUs: 20,
      maxVUs: 100,
    },
    burst: {
      executor: 'ramping-arrival-rate',
      exec: 'burst',
      startRate: 5,
      timeUnit: '1s',
      stages: [
        { target: Number(__ENV.BURST_RPS || 100), duration: '30s' },
        { target: Number(__ENV.BURST_RPS || 100), duration: '30s' },
        { target: 5, duration: '30s' },
      ],
      preAllocatedVUs: 50,
      maxVUs: 200,
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.01'],
    http_req_duration: ['p(50)<500', 'p(95)<1000', 'p(99)<2000'],
  },
};

const endpoints = [
  '/api/grants',
  '/api/grants/0',
  '/api/activity',
  '/api/stats',
];

function exercise(path) {
  const response = http.get(`${baseURL}${path}`, { tags: { name: path } });
  check(response, { 'status is not 5xx': (r) => r.status < 500 });
}

export function sustained() { exercise(endpoints[__ITER % endpoints.length]); }
export function burst() {
  for (const path of endpoints) exercise(path);
  sleep(0.1);
}
