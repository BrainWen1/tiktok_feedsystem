import http from 'k6/http';
import exec from 'k6/execution';
import { Trend } from 'k6/metrics';
import { BASE_URL, TOKENS, SUMMARY_TREND_STATS, authHeaders, recordResponse, hash32 } from './common.js';

const VUS = Number(__ENV.VUS || 5);
const DURATION = __ENV.DURATION || '15s';

export const options = {
  scenarios: {
    read_mix: {
      executor: 'constant-vus',
      vus: VUS,
      duration: DURATION,
      gracefulStop: '10s',
    },
  },
  thresholds: {
    biz_unexpected: ['rate<0.01'],
    biz_rate_limited: ['rate<0.01'],
  },
  summaryTrendStats: SUMMARY_TREND_STATS,
};

const detailDuration = new Trend('read_detail_duration', true);
const commentDuration = new Trend('read_comment_duration', true);
const feedFollowingDuration = new Trend('read_feed_following_duration', true);
const notificationDuration = new Trend('read_notification_duration', true);
const messageHistoryDuration = new Trend('read_message_history_duration', true);
const messageSessionsDuration = new Trend('read_message_sessions_duration', true);
const profileDuration = new Trend('read_profile_duration', true);

export default function () {
  const n = exec.scenario.iterationInTest;
  const users = TOKENS.users;
  const userIndex = n % users.length;
  const user = users[userIndex];
  const headers = authHeaders(user.token);
  const pick = hash32(n) % 100;

  let res;
  let trend;

  if (pick < 30) {
    // 30% 视频详情：视频 ID 在 5001..7000 内轮转
    const vid = 5001 + (hash32(n + 11) % 2000);
    res = http.get(`${BASE_URL}/video/${vid}`, { headers, tags: { endpoint: 'video_detail' } });
    trend = detailDuration;
  } else if (pick < 50) {
    // 20% 评论列表
    const vid = 5001 + (hash32(n + 23) % 2000);
    res = http.get(`${BASE_URL}/comment/list?video_id=${vid}&page_size=10`, {
      headers,
      tags: { endpoint: 'comment_list' },
    });
    trend = commentDuration;
  } else if (pick < 60) {
    // 10% 关注流：需要 token，按 userID 限流，token 池会分散用户
    res = http.get(`${BASE_URL}/feed/listByFollowing?limit=10`, {
      headers,
      tags: { endpoint: 'feed_following' },
    });
    trend = feedFollowingDuration;
  } else if (pick < 75) {
    // 15% 通知列表
    res = http.get(`${BASE_URL}/notification/list?page_size=10`, {
      headers,
      tags: { endpoint: 'notification_list' },
    });
    trend = notificationDuration;
  } else if (pick < 85) {
    // 10% 私信历史
    const target = users[(userIndex + 1) % users.length].id;
    res = http.get(`${BASE_URL}/message/history?target_id=${target}&page_size=10`, {
      headers,
      tags: { endpoint: 'message_history' },
    });
    trend = messageHistoryDuration;
  } else if (pick < 90) {
    // 5% 会话列表
    res = http.get(`${BASE_URL}/message/sessions?limit=10`, {
      headers,
      tags: { endpoint: 'message_sessions' },
    });
    trend = messageSessionsDuration;
  } else {
    // 10% 用户资料
    res = http.get(`${BASE_URL}/user/profile`, {
      headers,
      tags: { endpoint: 'user_profile' },
    });
    trend = profileDuration;
  }

  trend.add(res.timings.duration);
  recordResponse(res);
}
