// 端到端 HTTP 分布式锁压测脚本。
//
// 所有请求都走分片上传接口：
//   POST /video/chunk/upload?upload_id=...&index=0
// 该接口在 service 层会对 upload_id 维度的分布式锁执行 Lock/Unlock，
// 同时返回真实的 HTTP + Gin + Redis + 磁盘写入链路，适合对比 redis / etcd 锁后端的端到端差异。
//
// 两种模式：
//   TEST_MODE=multi  ：每个 VU 使用独立的 upload_id，锁 key 不冲突（无竞争）
//   TEST_MODE=single ：所有 VU 共用同一个 upload_id，竞争同一把锁（单 key 高竞争）
//
// 用法示例：
//   k6 run -e TEST_MODE=multi  -e VUS=16 -e DURATION=30s test/stress/lock_e2e.js
//   k6 run -e TEST_MODE=single -e VUS=16 -e DURATION=30s test/stress/lock_e2e.js

import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';
import exec from 'k6/execution';

const BASE_URL = (__ENV.BASE_URL || 'http://localhost/api').replace(/\/+$/, '');
const TEST_MODE = (__ENV.TEST_MODE || 'multi').toLowerCase();
const VUS = Number(__ENV.VUS || 8);
const DURATION = __ENV.DURATION || '30s';
const SLEEP_SECONDS = Number(__ENV.SLEEP_SECONDS || 0);
const USERNAME = __ENV.K6_USERNAME || 'k6_stress_user';
const PASSWORD = __ENV.K6_PASSWORD || 'K6Pass12345';
const TOKEN_OVERRIDE = __ENV.K6_TOKEN || '';

if (TEST_MODE !== 'multi' && TEST_MODE !== 'single') {
  throw new Error(`TEST_MODE must be "multi" or "single", got "${TEST_MODE}"`);
}
if (!Number.isInteger(VUS) || VUS <= 0) {
  throw new Error(`VUS must be a positive integer, got "${__ENV.VUS}"`);
}

// 分片上传业务里 400 是预期的“会话处理中/锁竞争失败”响应，不算传输层失败。
http.setResponseCallback(http.expectedStatuses(200, 400, 401));

const uploadOK = new Counter('upload_ok');
const lockBusy = new Counter('lock_busy');
const unexpectedErrors = new Rate('unexpected_errors');
const uploadDuration = new Trend('upload_duration', true);

export const options = {
  scenarios: {
    lock_e2e: {
      executor: 'constant-vus',
      vus: VUS,
      duration: DURATION,
      gracefulStop: '15s',
    },
  },
  thresholds: {
    // 只允许正常成功或预期的锁竞争 400；401/429/5xx/网络错误都判失败
    unexpected_errors: ['rate==0'],
    checks: ['rate>0.99'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

// 1 字节的 mp4 内容：会话 file_size=1，仅分片 0 且期望长度 1 字节。
const CHUNK_BODY = 'x';

function parseJSON(res) {
  try {
    return res.json();
  } catch (e) {
    return null;
  }
}

function apiPostJSON(path, payload, token) {
  const headers = { 'Content-Type': 'application/json' };
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  return http.post(`${BASE_URL}${path}`, JSON.stringify(payload), { headers });
}

function obtainToken() {
  if (TOKEN_OVERRIDE) {
    return TOKEN_OVERRIDE;
  }

  let res = apiPostJSON('/user/login', {
    user_name: USERNAME,
    password: PASSWORD,
  });
  let body = parseJSON(res);
  if (res.status === 200 && body && body.code === 200 && body.data && body.data.token) {
    return body.data.token;
  }

  // 首次运行先注册，再登录；注册失败（如账号已存在）不直接报错，交给后续登录判断。
  const regRes = apiPostJSON('/user/register', {
    user_name: USERNAME,
    password: PASSWORD,
  });
  res = apiPostJSON('/user/login', {
    user_name: USERNAME,
    password: PASSWORD,
  });
  body = parseJSON(res);
  if (res.status === 200 && body && body.code === 200 && body.data && body.data.token) {
    return body.data.token;
  }

  throw new Error(
    `failed to obtain access token: login status=${res.status} body=${res.body}; ` +
      `register status=${regRes.status} body=${regRes.body}`
  );
}

function createSession(token, label) {
  const res = apiPostJSON(
    '/video/chunk/create',
    {
      filename: `k6-${label}.mp4`,
      file_size: 1,
    },
    token
  );
  const body = parseJSON(res);
  if (
    res.status !== 200 ||
    !body ||
    body.code !== 200 ||
    !body.data ||
    !body.data.upload_id
  ) {
    throw new Error(
      `create upload session failed: status=${res.status} body=${res.body}`
    );
  }
  return body.data.upload_id;
}

export function setup() {
  const health = http.get(`${BASE_URL}/healthz`);
  if (health.status !== 200) {
    throw new Error(
      `health check failed: GET ${BASE_URL}/healthz status=${health.status} body=${health.body}`
    );
  }

  const token = obtainToken();
  const count = TEST_MODE === 'single' ? 1 : VUS;
  const uploadIDs = [];
  for (let i = 0; i < count; i++) {
    uploadIDs.push(createSession(token, `${TEST_MODE}-${i}`));
  }
  console.log(
    `[lock_e2e] mode=${TEST_MODE} vus=${VUS} duration=${DURATION} base_url=${BASE_URL} sessions=${uploadIDs.length}`
  );
  return { token, uploadIDs };
}

export default function (data) {
  let uploadID;
  if (TEST_MODE === 'single') {
    uploadID = data.uploadIDs[0];
  } else {
    const idx = (exec.vu.idInTest - 1) % data.uploadIDs.length;
    uploadID = data.uploadIDs[idx];
  }

  const url =
    `${BASE_URL}/video/chunk/upload?upload_id=${encodeURIComponent(uploadID)}&index=0`;
  const res = http.post(url, CHUNK_BODY, {
    headers: {
      Authorization: `Bearer ${data.token}`,
      'Content-Type': 'application/octet-stream',
    },
    tags: { name: 'UploadChunk' },
    timeout: '60s',
  });

  uploadDuration.add(res.timings.duration);

  const body = parseJSON(res);
  const ok = res.status === 200 && body && body.code === 200;
  const busy =
    res.status === 400 &&
    typeof res.body === 'string' &&
    res.body.indexOf('上传会话处理中') !== -1;

  unexpectedErrors.add(!(ok || busy));
  check(res, {
    'upload succeeded or lock busy': () => ok || busy,
  });

  if (ok) {
    uploadOK.add(1);
  } else if (busy) {
    lockBusy.add(1);
  }

  if (SLEEP_SECONDS > 0) {
    sleep(SLEEP_SECONDS);
  }
}

export function teardown(data) {
  if (!data || !data.token || !data.uploadIDs) {
    return;
  }
  const headers = { Authorization: `Bearer ${data.token}` };
  for (const uploadID of data.uploadIDs) {
    const res = http.post(
      `${BASE_URL}/video/chunk/cancel?upload_id=${encodeURIComponent(uploadID)}`,
      null,
      { headers, tags: { name: 'CancelSession' } }
    );
    if (res.status !== 200) {
      console.warn(
        `[lock_e2e] cleanup session ${uploadID} failed: status=${res.status} body=${res.body}`
      );
    }
  }
}
