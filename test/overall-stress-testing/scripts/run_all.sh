#!/usr/bin/env bash
# 一键整体压测入口：
#   1. 检查全栈健康；
#   2. 备份当前数据库 -> 恢复基线快照 -> 重新灌入测试数据与 token；
#   3. 清理上一轮压测 Redis 缓存/限流状态；
#   4. 后台收集日志、docker stats、RabbitMQ 队列；
#   5. 依次执行读（热缓存 / 冷缓存）、异步写、混合旅程多阶段压测；
#   6. 等待队列消费追平并输出汇总表。
#
# 常用覆盖参数：
#   STAGE_DURATION=20s READ_VUS_STAGES="5 10 20" \
#   WRITE_RATE_STAGES="5 10 20" MIXED_RATE_STAGES="10 20 40" \
#   bash test/overall-stress-testing/scripts/run_all.sh
#
#   RESET_DB=0：不恢复最初快照，仅在现有库上重建 stress_ 测试数据
#   SKIP_COLD=1：跳过冷缓存读阶段

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TEST_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
ROOT="$(cd "$TEST_DIR/../.." && pwd)"
cd "$ROOT"

BASE_URL="${BASE_URL:-http://localhost/api}"
STAGE_DURATION="${STAGE_DURATION:-15s}"
SMOKE_DURATION="${SMOKE_DURATION:-5s}"
READ_VUS_STAGES="${READ_VUS_STAGES:-5 10 20}"
COLD_READ_VUS="${COLD_READ_VUS:-10}"
WRITE_RATE_STAGES="${WRITE_RATE_STAGES:-5 10 20}"
MIXED_RATE_STAGES="${MIXED_RATE_STAGES:-10 20 40}"
RESET_DB="${RESET_DB:-1}"
SKIP_COLD="${SKIP_COLD:-0}"
QUEUE_TIMEOUT="${QUEUE_TIMEOUT:-60}"
MQ_USER="${MQ_USER:-admin}"
MQ_PASS="${MQ_PASS:-password123}"
REDIS_PASSWORD="${REDIS_PASSWORD:-123456}"
MYSQL_PASSWORD="${MYSQL_PASSWORD:-123456}"

RUN_ID="$(date +%Y%m%d-%H%M%S)"
RUN_DIR="$TEST_DIR/results/run-$RUN_ID"
mkdir -p "$RUN_DIR"

SNAPSHOT="$TEST_DIR/.local/feedsystem-before-stress.sql"
PIDS=()
FAILURES=()
STAGE_FILES=()

for cmd in docker k6 jq curl python3; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "ERROR: 缺少命令 $cmd" >&2
    exit 1
  fi
done

cleanup() {
  local pid
  for pid in "${PIDS[@]:-}"; do
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
    fi
  done
  wait 2>/dev/null || true
  PIDS=()
}
trap cleanup EXIT INT TERM

wait_health() {
  local deadline=$((SECONDS + 60))
  while (( SECONDS < deadline )); do
    if curl -fsS "$BASE_URL/healthz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

queue_json() {
  curl -s -u "$MQ_USER:$MQ_PASS" "http://localhost:15672/api/queues/%2F/$1" || true
}

queue_pending() {
  local body
  body="$(queue_json "$1")"
  jq -r '((.messages_ready // 0) + (.messages_unacknowledged // 0))' <<<"$body" 2>/dev/null || echo 0
}

queue_total() {
  local body
  body="$(queue_json "$1")"
  jq -r '(.messages // 0)' <<<"$body" 2>/dev/null || echo 0
}

wait_queues() {
  local label="$1"
  local deadline=$((SECONDS + QUEUE_TIMEOUT))
  local pending=0 dlq=0 n
  while (( SECONDS < deadline )); do
    pending=0
    dlq=0
    for q in like.events comment.events; do
      n="$(queue_pending "$q")"
      pending=$((pending + ${n:-0}))
    done
    for q in like.events.dlx comment.events.dlx; do
      n="$(queue_total "$q")"
      dlq=$((dlq + ${n:-0}))
    done
    if (( pending == 0 )); then
      echo "queues drained after $label: pending=0 dlq=$dlq"
      if (( dlq > 0 )); then
        FAILURES+=("DLQ non-zero after $label: $dlq")
        return 1
      fi
      return 0
    fi
    sleep 2
  done
  echo "WARN: queue drain timeout after $label (pending=$pending dlq=$dlq)"
  FAILURES+=("queue drain timeout after $label")
  return 1
}

run_k6_stage() {
  local name="$1"
  local script="$2"
  shift 2
  local json="$RUN_DIR/$name.json"
  local log="$RUN_DIR/$name.txt"
  local code

  echo
  echo "▶ stage: $name"
  set +e
  k6 run --no-color --quiet --summary-export="$json" \
    -e BASE_URL="$BASE_URL" "$@" "$script" 2>&1 | tee "$log"
  code=${PIPESTATUS[0]}
  set -e
  if (( code != 0 )); then
    echo "⚠ stage failed: $name (exit=$code)"
    FAILURES+=("$name(exit=$code)")
  fi
  STAGE_FILES+=("$name|$json")
}

echo "== [1/7] 检查全栈健康"
docker compose up -d >/dev/null
if ! wait_health; then
  echo "健康检查失败，尝试重启 nginx 后重试..."
  docker compose restart nginx >/dev/null 2>&1 || true
  sleep 2
  if ! wait_health; then
    echo "ERROR: $BASE_URL/healthz 不可用" >&2
    exit 1
  fi
fi
docker compose ps

echo
echo "== [2/7] 备份当前数据库到 $RUN_DIR/feedsystem-before-run.sql"
docker compose exec -T mysql mysqldump -uroot -p"$MYSQL_PASSWORD" \
  --single-transaction --routines --triggers feedsystem \
  > "$RUN_DIR/feedsystem-before-run.sql"

echo
echo "== [3/7] 重置状态并准备测试数据"
if [[ "$RESET_DB" == "1" && -f "$SNAPSHOT" ]]; then
  echo "恢复基线快照: $SNAPSHOT"
  docker compose stop backend-worker >/dev/null 2>&1 || true
  docker compose exec -T mysql mysql -uroot -p"$MYSQL_PASSWORD" feedsystem < "$SNAPSHOT"
  docker compose start backend-worker >/dev/null 2>&1 || true
  sleep 1
else
  echo "跳过快照恢复（RESET_DB=$RESET_DB），仅重建 stress_ 测试数据段"
fi

if ! python3 "$SCRIPT_DIR/seed_stress_data.py" > "$RUN_DIR/seed.log" 2>&1; then
  echo "ERROR: 测试数据准备失败：" >&2
  cat "$RUN_DIR/seed.log" >&2
  exit 1
fi
if ! python3 "$SCRIPT_DIR/generate_tokens.py" > "$RUN_DIR/tokens.log" 2>&1; then
  echo "ERROR: token 生成失败：" >&2
  cat "$RUN_DIR/tokens.log" >&2
  exit 1
fi
if ! python3 "$SCRIPT_DIR/reset_redis_stress.py" > "$RUN_DIR/redis-reset.log" 2>&1; then
  echo "ERROR: Redis 状态清理失败：" >&2
  cat "$RUN_DIR/redis-reset.log" >&2
  exit 1
fi
cat "$RUN_DIR/seed.log" | tail -n 3
cat "$RUN_DIR/tokens.log"
cat "$RUN_DIR/redis-reset.log"

echo
echo "== [4/7] 启动日志 / 资源 / RabbitMQ 队列采集"
docker compose logs -f -t backend-api backend-worker > "$RUN_DIR/logs.log" 2>&1 &
PIDS+=($!)
(
  while true; do
    date '+%F %T'
    docker stats --no-stream --format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.BlockIO}}\t{{.NetIO}}'
    sleep 2
  done
) > "$RUN_DIR/docker-stats.log" 2>&1 &
PIDS+=($!)
(
  while true; do
    echo "=== $(date '+%F %T')"
    for q in like.events comment.events like.events.dlx comment.events.dlx; do
      echo "--- $q"
      queue_json "$q" | jq -c '{name, messages, messages_ready, messages_unacknowledged, consumers}' 2>/dev/null || true
    done
    sleep 5
  done
) > "$RUN_DIR/rabbitmq-queues.log" 2>&1 &
PIDS+=($!)

echo
echo "== [5/7] 执行多阶段压测（STAGE_DURATION=$STAGE_DURATION）"

run_k6_stage "00-smoke-read" "$SCRIPT_DIR/read_mix.js" -e VUS=2 -e DURATION="$SMOKE_DURATION"

for vus in $READ_VUS_STAGES; do
  run_k6_stage "read-warm-v${vus}" "$SCRIPT_DIR/read_mix.js" -e VUS="$vus" -e DURATION="$STAGE_DURATION"
done

if [[ "$SKIP_COLD" != "1" ]]; then
  echo
  echo "清理压测相关缓存，进入冷缓存读阶段..."
  python3 "$SCRIPT_DIR/reset_redis_stress.py" > "$RUN_DIR/redis-reset-cold.log" 2>&1
  cat "$RUN_DIR/redis-reset-cold.log"
  run_k6_stage "read-cold-v${COLD_READ_VUS}" "$SCRIPT_DIR/read_mix.js" \
    -e VUS="$COLD_READ_VUS" -e DURATION="$STAGE_DURATION"
fi

PAIR_SLOT=0
for rate in $WRITE_RATE_STAGES; do
  run_k6_stage "write-r${rate}" "$SCRIPT_DIR/write_mix.js" \
    -e RATE="$rate" -e DURATION="$STAGE_DURATION" -e PAIR_SLOT="$PAIR_SLOT"
  PAIR_SLOT=$((PAIR_SLOT + 1))
  wait_queues "write-r${rate}" || true
done

for rate in $MIXED_RATE_STAGES; do
  run_k6_stage "mixed-r${rate}" "$SCRIPT_DIR/mixed_journey.js" \
    -e RATE="$rate" -e DURATION="$STAGE_DURATION" -e PAIR_SLOT="$PAIR_SLOT"
  PAIR_SLOT=$((PAIR_SLOT + 1))
  wait_queues "mixed-r${rate}" || true
done
wait_queues "final" || true

echo
echo "== [6/7] 保存最终快照"
docker compose exec -T redis redis-cli --no-auth-warning -a "$REDIS_PASSWORD" INFO stats \
  > "$RUN_DIR/redis-stats.txt" 2>&1 || true
docker compose exec -T redis redis-cli --no-auth-warning -a "$REDIS_PASSWORD" INFO memory \
  >> "$RUN_DIR/redis-stats.txt" 2>&1 || true
docker compose exec -T mysql mysql -uroot -p"$MYSQL_PASSWORD" feedsystem \
  -e "SHOW GLOBAL STATUS LIKE 'Threads_connected'; SHOW PROCESSLIST;" \
  > "$RUN_DIR/mysql-status.txt" 2>&1 || true
docker compose exec -T mysql mysql -uroot -p"$MYSQL_PASSWORD" feedsystem -N -B \
  -e "SELECT 'likes_stress', COUNT(*) FROM likes WHERE video_id BETWEEN 5001 AND 7000 UNION ALL SELECT 'comments_stress', COUNT(*) FROM comments WHERE video_id BETWEEN 5001 AND 7000 OR id BETWEEN 10001 AND 13000 UNION ALL SELECT 'notifications_stress', COUNT(*) FROM notifications WHERE id BETWEEN 20001 AND 23000 OR actor_id BETWEEN 1001 AND 1200;" \
  > "$RUN_DIR/db-counts.txt" 2>&1 || true
for q in like.events comment.events like.events.dlx comment.events.dlx; do
  queue_json "$q" | jq -c '{name, messages, messages_ready, messages_unacknowledged, consumers}' \
    >> "$RUN_DIR/rabbitmq-final.txt" 2>/dev/null || true
done

cleanup
trap - EXIT INT TERM

echo
echo "== [7/7] 汇总"
printf "stage\treqs\trps\tp50_ms\tp95_ms\tp99_ms\tunexpected%%\t429%%\n" | tee "$RUN_DIR/summary.tsv"
for entry in "${STAGE_FILES[@]:-}"; do
  [[ -n "$entry" ]] || continue
  name="${entry%%|*}"
  file="${entry#*|}"
  [[ -f "$file" ]] || continue
  jq -r --arg n "$name" '[
    $n,
    ((.metrics.http_reqs.count // 0) | tostring),
    (((.metrics.http_reqs.rate // 0) * 100 | round / 100) | tostring),
    (((.metrics.http_req_duration.med // 0) * 100 | round / 100) | tostring),
    (((.metrics.http_req_duration."p(95)" // 0) * 100 | round / 100) | tostring),
    (((.metrics.http_req_duration."p(99)" // 0) * 100 | round / 100) | tostring),
    (((.metrics.biz_unexpected.value // 0) * 10000 | round / 100) | tostring) + "%",
    (((.metrics.biz_rate_limited.value // 0) * 10000 | round / 100) | tostring) + "%"
  ] | @tsv' "$file" | tee -a "$RUN_DIR/summary.tsv"
done

echo
echo "本次结果目录: $RUN_DIR"
echo "关键文件: summary.tsv / *.json(k6) / *.txt(k6日志) / logs.log / docker-stats.log / rabbitmq-queues.log"
if ((${#FAILURES[@]} > 0)); then
  echo
  echo "存在未通过的阶段或队列检查:"
  printf '  - %s\n' "${FAILURES[@]}"
  exit 1
fi
echo "所有阶段均通过阈值。"
