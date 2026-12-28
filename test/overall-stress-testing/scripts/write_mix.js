import http from 'k6/http';
import exec from 'k6/execution';
import { Trend } from 'k6/metrics';
import { BASE_URL, TOKENS, SUMMARY_TREND_STATS, authHeaders, recordResponse, hash32 } from './common.js';

const RATE = Number(__ENV.RATE || 5);
const PAIR_SLOT = Number(__ENV.PAIR_SLOT || 0);
const DURATION = __ENV.DURATION || '15s';
const PRE_ALLOCATED = Math.max(10, Math.min(200, Math.ceil(RATE * 3)));

export const options = {
  scenarios: {
    write_mix: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: PRE_ALLOCATED,
      maxVUs: Math.max(PRE_ALLOCATED * 2, 200),
      gracefulStop: '15s',
    },
  },
  thresholds: {
    biz_unexpected: ['rate<0.01'],
    biz_rate_limited: ['rate<0.01'],
  },
  summaryTrendStats: SUMMARY_TREND_STATS,
};

const likeDuration = new Trend('write_like_duration', true);
const commentDuration = new Trend('write_comment_duration', true);

export default function () {
  const n = exec.scenario.iterationInTest;
  const users = TOKENS.users;
  const userIndex = n % users.length;
  const user = users[userIndex];
  // 每个用户每轮访问对应唯一 k，配合种子公式生成不重复的 (user, video) 点赞对
  const k = Math.floor(n / users.length);
  const isLike = hash32(n) % 2 === 0;

  let res;
  let trend;

  if (isLike) {
    const pairOffset = 100 + PAIR_SLOT * 100 + k;
    const videoIdx = (userIndex * 13 + pairOffset * 37) % 2000;
    const vid = 5001 + videoIdx;
    res = http.post(`${BASE_URL}/like/like`, JSON.stringify({ video_id: vid }), {
      headers: authHeaders(user.token, true),
      tags: { endpoint: 'like' },
    });
    trend = likeDuration;
  } else {
    const videoIdx = (userIndex * 17 + 3 + k * 13) % 2000;
    const vid = 5001 + videoIdx;
    res = http.post(
      `${BASE_URL}/comment/publish`,
      JSON.stringify({ video_id: vid, content: `stress_load_comment_${n}` }),
      {
        headers: authHeaders(user.token, true),
        tags: { endpoint: 'comment_publish' },
      },
    );
    trend = commentDuration;
  }

  trend.add(res.timings.duration);
  recordResponse(res);
}
