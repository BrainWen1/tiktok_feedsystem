import http from 'k6/http';
import exec from 'k6/execution';
import { Trend } from 'k6/metrics';
import { BASE_URL, TOKENS, SUMMARY_TREND_STATS, authHeaders, recordResponse, hash32 } from './common.js';

const RATE = Number(__ENV.RATE || 10);
const PAIR_SLOT = Number(__ENV.PAIR_SLOT || 0);
const DURATION = __ENV.DURATION || '15s';
const PRE_ALLOCATED = Math.max(10, Math.min(200, Math.ceil(RATE * 2)));

export const options = {
  scenarios: {
    mixed_journey: {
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

const feedDuration = new Trend('journey_feed_duration', true);
const detailDuration = new Trend('journey_detail_duration', true);
const commentListDuration = new Trend('journey_comment_list_duration', true);
const notificationDuration = new Trend('journey_notification_duration', true);
const writeDuration = new Trend('journey_write_duration', true);

function getAndRecord(url, headers, tags, trend) {
  const res = http.get(url, { headers, tags });
  trend.add(res.timings.duration);
  recordResponse(res);
}

export default function () {
  const n = exec.scenario.iterationInTest;
  const users = TOKENS.users;
  const userIndex = n % users.length;
  const user = users[userIndex];
  const headers = authHeaders(user.token);
  const k = Math.floor(n / users.length);

  // 浏览关注流 -> 看视频详情 -> 看评论列表
  getAndRecord(`${BASE_URL}/feed/listByFollowing?limit=10`, headers, { endpoint: 'feed_following' }, feedDuration);

  const vid = 5001 + (hash32(n + 7) % 2000);
  getAndRecord(`${BASE_URL}/video/${vid}`, headers, { endpoint: 'video_detail' }, detailDuration);

  const commentVid = 5001 + (hash32(n + 19) % 2000);
  getAndRecord(
    `${BASE_URL}/comment/list?video_id=${commentVid}&page_size=10`,
    headers,
    { endpoint: 'comment_list' },
    commentListDuration,
  );

  // 交互：一半点赞、一半发评论（与 write_mix 使用不同的点赞对，避免重复点赞）
  if (hash32(n + 3) % 2 === 0) {
    const pairOffset = 100 + PAIR_SLOT * 100 + k;
    const videoIdx = (userIndex * 13 + pairOffset * 37) % 2000;
    const likeVid = 5001 + videoIdx;
    const res = http.post(`${BASE_URL}/like/like`, JSON.stringify({ video_id: likeVid }), {
      headers: authHeaders(user.token, true),
      tags: { endpoint: 'like' },
    });
    writeDuration.add(res.timings.duration);
    recordResponse(res);
  } else {
    const videoIdx = (userIndex * 17 + 5 + k * 11) % 2000;
    const commentVidForWrite = 5001 + videoIdx;
    const res = http.post(
      `${BASE_URL}/comment/publish`,
      JSON.stringify({ video_id: commentVidForWrite, content: `stress_journey_comment_${n}` }),
      {
        headers: authHeaders(user.token, true),
        tags: { endpoint: 'comment_publish' },
      },
    );
    writeDuration.add(res.timings.duration);
    recordResponse(res);
  }

  // 再看一眼通知列表
  getAndRecord(
    `${BASE_URL}/notification/list?page_size=10`,
    headers,
    { endpoint: 'notification_list' },
    notificationDuration,
  );
}
