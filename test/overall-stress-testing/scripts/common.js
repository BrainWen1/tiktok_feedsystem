import http from 'k6/http';
import { Counter, Rate } from 'k6/metrics';

// 业务失败（400/401）由真实状态码体现，k6 内置 http_req_failed 只统计 5xx/网络错误。
http.setResponseCallback(http.expectedStatuses(200, 400, 401, 429));

export const bizOk = new Counter('biz_ok');
export const bizUnexpected = new Rate('biz_unexpected');
export const bizRateLimited = new Rate('biz_rate_limited');

const tokenFile = __ENV.TOKENS_FILE || '../.local/tokens.json';
export const TOKENS = JSON.parse(open(tokenFile));
export const BASE_URL = (__ENV.BASE_URL || 'http://localhost/api').replace(/\/+$/, '');

export const SUMMARY_TREND_STATS = ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'];

export function authHeaders(token, asJson = false) {
  const headers = { Authorization: `Bearer ${token}` };
  if (asJson) {
    headers['Content-Type'] = 'application/json';
  }
  return headers;
}

// 记录一次业务响应；返回 true 表示 200 且业务 code=200。
export function recordResponse(res) {
  let body = null;
  try {
    body = res.json();
  } catch (e) {
    body = null;
  }

  if (res.status === 200 && body && body.code === 200) {
    bizUnexpected.add(false);
    bizRateLimited.add(false);
    bizOk.add(1);
    return true;
  }

  if (res.status === 429) {
    bizUnexpected.add(false);
    bizRateLimited.add(true);
    return false;
  }

  bizUnexpected.add(true);
  bizRateLimited.add(false);
  console.warn(
    `unexpected response status=${res.status} body=${String(res.body).slice(0, 200)}`,
  );
  return false;
}

// 用确定性哈希打散“用户池 / 接口权重”选择，避免 VU 编号与接口类别强相关导致单用户触发限流。
export function hash32(n) {
  let x = Math.imul(n + 1, 2654435761) >>> 0;
  x ^= x >>> 16;
  x = Math.imul(x, 2246822519) >>> 0;
  x ^= x >>> 13;
  return x >>> 0;
}
