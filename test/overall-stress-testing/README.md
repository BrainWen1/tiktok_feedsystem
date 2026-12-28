# 项目级整体压测章程（k6）

本文约定整个项目在 `Docker Compose` 全栈环境下的整体压测范围、准备工作和执行方法。目标是回答：

- 整套系统（Nginx + API + Worker + MySQL + Redis + RabbitMQ + SSE）在混合流量下的吞吐和尾延迟是多少；
- 异步写链路是否会出现 MQ 积压、消费滞后、DLQ、最终不一致；
- 瓶颈优先出现在哪一层，能给出可复现的数据而不是单个接口的孤立数字。

> 分片上传分布式锁的专项压测见 [`../stress/README.md`](../stress/README.md)，锁层微基准与对比报告见 `backend/docs/distributed-lock/`、`backend/docs/lock-e2e/`。项目级压测不重复做单 key 抢锁对比，只把上传作为可选专项覆盖。

---

## 1. 测试面与注意事项

### 1.1 测试面

项目共有 46 条 API 路径，不需要也不应该用同一套参数“平均地打一遍”。按下表拆成不同测试面，分别设计脚本和判定标准。

| 测试面 | 覆盖链路 | 代表接口 / 流程 | 重点观察 |
| --- | --- | --- | --- |
| 读链路（热点/冷缓存） | k6 → Nginx → Gin → Redis → MySQL | `GET /api/video/:id`、`GET /api/video/list`、`GET /api/comment/list`、`GET /api/user/profile`、`GET /api/notification/list`、`GET /api/message/sessions`、`GET /api/message/history`、`GET /api/feed/listByFollowing` | 吞吐、p50/p95/p99、5xx、Redis 命中率、MySQL 慢查询与连接数 |
| 公开 Feed 读路径 | k6 → Nginx → Gin → DB/缓存 | `GET /api/feed/list`、`/feed/listByPopularity`、`/feed/listByLikesCount`、`/feed/listByTag` | 注意这些接口共用按 IP 的 `feed_read` 限流，容量测试前先看 1.3 节 |
| 异步写链路 | API → RabbitMQ → Worker → MySQL / Redis / 通知 | `POST /api/like/like`、`/like/unlike`、`POST /api/comment/publish`、`/comment/delete` | HTTP 只测到“投递成功”，必须同时看队列深度、消费速率、DLQ 和最终落库/缓存一致性 |
| 同步写链路 | API → MySQL / Redis | `POST /api/social/follow`、`/social/unfollow`、`POST /api/message/send`、资料修改等 | DB 写入、行锁/唯一索引冲突、Redis 缓存同步、通知异步 goroutine |
| 混合用户旅程 | 读 + 写按业务比例混合 | 浏览 Feed/详情 → 点赞/评论 → 查看通知/会话 | 系统综合吞吐、读写在资源上的相互挤占、尾延迟放大 |
| 限流与鉴权正确性 | Nginx → API 中间件 | 注册、登录、刷新、上传、点赞/评论、Feed | 单独验证 429/401 的行为和限流 key 维度，**不要混进容量压测** |
| 上传链路（可选专项） | Nginx → API → 本地磁盘 / 分布式锁 | `POST /api/video/upload_video`、分片 `/api/video/chunk/*`、`/video/upload_cover`、`/video/publish` | 磁盘 fsync/IO、100MB 上限、每用户 5 次/分钟限流、文件清理 |
| SSE 实时推送（单独场景） | `/sse/ticket` → `GET /sse` → Redis Pub/Sub → Hub | 建立 N 条长连接，另一端触发点赞/评论/私信 | 连接成功率、消息延迟/丢失、断线重连、API 内存与文件描述符；不能用普通请求 RPS 衡量 |
| 故障降级（后续阶段） | 停掉 Redis / RabbitMQ / Worker | Redis 不可用、MQ 不可用时的同步回退 | 降级是否一致、错误率、恢复后是否积压/重复处理；先完成正常容量基线再做 |

### 1.2 必须遵守的注意事项

#### 1）限流会先把压测流量拦下来

接口限流配置在 `backend/internal/router/router.go`：

| 接口 / 作用域 | 阈值 | 限流 key |
| --- | --- | --- |
| `POST /user/register` | 5 次/分钟 | IP |
| `POST /user/login` | 10 次/分钟 | IP |
| `POST /user/refresh` | 20 次/分钟 | IP |
| `POST /user/change_password` | 5 次/分钟 | userID |
| `POST /video/upload_video` | 5 次/分钟 | userID |
| `POST /user/upload_avatar`、`POST /video/upload_cover` | 10 次/分钟 | userID |
| 公开 Feed：`/feed/list`、`/feed/listByPopularity`、`/feed/listByLikesCount`、`/feed/listByTag` | 120 次/分钟（四个接口共用同一个 `feed_read` + IP key） | IP |
| `GET /feed/listByFollowing` | 120 次/分钟 | userID |
| `POST /like/like`、`/like/unlike` | 30 次/分钟（两个接口共用 `like_action`） | userID |
| `POST /comment/publish`、`/comment/delete` | 30 次/分钟（两个接口共用 `comment_action`） | userID |

注意事项：

- **登录、注册不能放在压测循环里**。压测前准备用户和 token，脚本启动时读取，不要每个 VU/迭代重新注册登录。
- 容量压测中出现 429 通常说明测到的是限流器，不是业务容量。要么准备足够多的独立用户把单用户速率压到阈值以下，要么把限流验证拆成单独场景。
- **单台压测机访问公开 Feed 受同一个 IP 的 120 次/分钟限制**（四个公开 Feed 接口共享额度）。从本机压公开 Feed 最多约 2 req/s；高吞吐读测试优先用 `GET /api/feed/listByFollowing`（按 userID 限流，需要用户池），或者只把公开 Feed 放到低速率/限流正确性场景。
- 用户池大小估算：
  - Feed 读：每用户 2 req/s，目标 RPS 为 `X` 时至少准备 `X / 2` 个用户（再留余量）；
  - 点赞/评论写：每用户 0.5 req/s，目标 RPS 为 `X` 时至少准备 `2X` 个用户（按 userID 分片，不能所有 VU 共用一个 token）。
- 脚本里要为 `429` 单独计数；同时通过 k6 的 `http.setResponseCallback(http.expectedStatuses(...))` 把预期业务响应和网络/5xx 错误分开，否则 `http_req_failed` 会被预期 4xx 污染。

#### 2）点赞/评论是异步写，HTTP 成功不等于链路完成

点赞、评论由 API 投递到 RabbitMQ（`like.events`、`comment.events`），Worker 异步落库、同步 Redis 计数/视图并处理通知：

- 压测期间必须监控两个业务队列及死信队列：`like.events`、`comment.events`、`like.events.dlx`、`comment.events.dlx`。
- 压测结束后等待队列深度和 unacked 归零，再抽查数据库、Redis 计数、通知表是否与发送量一致；DLQ 必须为 0。
- 不要压测一结束就删数据或重置环境，否则无法判断 Worker 是否追平，也测不到最终一致性。
- 压测时还要观察 **Worker 消费速率是否跟不上 API 投递速率**。API p95 很好但队列持续增长，仍然说明系统整体容量不足。

#### 3）业务幂等/唯一约束会影响写请求成功率

- 同一个 `(user_id, video_id)` 重复点赞会返回业务失败（已点赞），取消未点赞视频也会失败；**点赞压测要给不同 VU/迭代分配不同的 `(用户, 视频)` 组合**，或严格交替且等待异步落库完成。
- 点赞和取消点赞是异步落库，刚发出 `like` 立刻发 `unlike` 很可能查到旧状态；不要在无等待的情况下快速交替。
- 关注同一博主是幂等的；重复关注不会重复写库/重复发通知，不能用来制造写负载，应该用不同的 `(用户, 博主)` 组合。
- 评论可重复发到同一视频，但内容校验要求非空、不超长且只包含合法字符；批量造数时用一个测试前缀便于统计和清理。
- 删除评论需要真实存在的 `comment_id`；先准备可删除的数据，或把删除从主容量脚本中拆出去。

#### 4）数据与缓存状态必须隔离

- 压测写入会污染业务数据，进而影响分页结果、Feed 排序和缓存命中。必须在独立的测试环境/测试数据上运行，不要对需要保留的数据执行重置。
- 每轮测试前记录并固定数据状态（用户数、视频数、关注关系、点赞关系、缓存状态）；不同轮次之间要么恢复数据库快照，要么使用新的测试数据。
- **热缓存与冷缓存要分开测**：
  - 热缓存：先预热常用详情/列表请求，再开始计时；
  - 冷缓存：测试前清空 Redis（测试环境执行 `FLUSHDB` 或重启 Redis 清空数据卷），同时注意这会清掉限流计数、SSE ticket 等临时 key，必须在没有压测流量时操作。
- 上传测试会在 `backend/assets/upload/` 产生文件；MySQL 写入也会增长。测试前检查磁盘余量，测试后清理，不要反复跑上传把磁盘打满。

#### 5）压测机与被测系统在同一台虚拟机

- `docker compose` 下 k6 通过 Nginx 访问服务，k6、Nginx、API、Worker、MySQL、Redis、RabbitMQ 共享同一份 CPU/内存/磁盘，测出来的上限是**整机容量**，不是单个服务的绝对性能。
- 压测时避免同时运行编译、`docker compose build`、前端构建等重任务。
- 必须同时记录 `docker stats` 等资源数据；没有服务端数据的 k6 结果只能说明“客户端看到多慢”，不能说明瓶颈在哪。

#### 6）入口和配置约定

- 统一经 Nginx 压测：`http://localhost/api/...`；SSE 的 EventSource 路径是 `http://localhost/sse?ticket=...`（不带 `/api` 前缀）。
- 修改或重建后端容器后重启 Nginx，避免 Nginx 缓存旧容器 IP 造成 502：

  ```bash
  docker compose restart nginx
  ```

- 容器配置以根目录 `.env.docker` 为准（`env_file` 优先于镜像里的 `.env.dev`）。整体压测默认使用 `LOCK_BACKEND=redis`；需要测 etcd 锁时另用 `docker-compose.etcd.yml` 叠加编排，不要在整体容量压测中随意切换锁后端，否则两轮结果不可比较。
- 非 SSE 场景不要有大量长连接挤占 Nginx 连接/文件描述符；SSE 测试单独执行。

#### 7）结果判定口径要在测试前定好

- 区分：网络错误、5xx、业务失败（如“已点赞”）、预期限流（429）。容量压测的阈值通常只约束网络错误/5xx/非预期业务失败。
- `http_req_failed` 默认把 4xx 也算失败，脚本应显式约定哪些状态码是预期响应；自定义指标（业务成功、业务失败、429、5xx）与 k6 内置指标一起导出。
- 每轮测试固定并记录：脚本名、VU/到达率、持续时间、预热时长、缓存冷热、种子数据规模、并发用户池大小、镜像提交号、结果文件。没有这些信息的结果不可比较。

---

## 2. 测试准备

### 2.1 环境检查

1. 准备完整全栈环境（根目录执行）：

   ```bash
   # 首次需要先构建前端
   cd frontend && npm ci && npm run build && cd ..
   docker compose build backend-api backend-worker
   docker compose up -d
   docker compose restart nginx
   docker compose ps
   ```

2. 确认配置与健康状态：

   ```bash
   # 确认 .env.docker 中 LOCK_BACKEND=redis，且中间件配置正确
   grep -E '^(APP_ENV|LOCK_BACKEND|MYSQL_DSN|REDIS_ADDR|MQ_HOST)=' .env.docker

   # API 经 Nginx 可访问
   curl -fsS http://localhost/api/healthz

   # 确认锁后端和服务已启动
   docker compose logs --tail=100 backend-api backend-worker | grep -E 'locker initialized|error|Error' || true
   ```

   期望 `backend-api`、`backend-worker`、`mysql`、`redis`、`rabbitmq`、`nginx` 均为运行/健康状态；API 日志中锁后端为 `redis`。

3. 检查 k6 可用：

   ```bash
   k6 version
   ```

4. 检查磁盘空间（上传、MySQL 数据会增长）：

   ```bash
   df -h .
   ```

### 2.2 测试数据准备

压测脚本不应依赖“运行中注册大量用户”，也不应从空库开始。建议在压测前准备并记录下列数据（规模可按机器性能和场景调整，先用较小规模验证脚本，再扩大）：

| 数据 | 建议初始规模 | 用途 / 要求 |
| --- | --- | --- |
| 测试用户 | 100～200 个起，按压测目标增加 | 全部使用独立用户名；分成读用户池和写用户池；记录 userID |
| JWT access token | 与用户一一对应，提前批量准备好 | 默认有效期由 `JWT_EXPIRE_HOUR` 决定（未配置时默认 24h）；不要再受登录 10 次/分钟限制 |
| 视频 | 1,000～5,000 条 | 分布在不同作者、标签、创建时间、热度下，保证分页有多页 |
| 关注关系 | 每个测试用户关注若干作者 | 用于 `/feed/listByFollowing`、社交列表和通知数据 |
| 点赞/评论 | 一批存量数据 | 用于详情/评论列表读场景；不要与写场景预期的组合冲突 |
| 通知 / 私信 | 每用户若干条 | 用于通知列表、未读数、会话列表和历史消息读场景 |
| 标签 | 5～10 个 | 用于 `/feed/listByTag` |

#### 当前已准备的测试数据（2026-12-28）

数据由 [`scripts/seed_stress_data.py`](scripts/seed_stress_data.py) 生成，全部使用独立 ID 段与 `stress_` 前缀，不影响已有数据。重复执行脚本会先删除这些测试数据再重建。

| 数据 | 当前数量 | ID / 前缀 | 说明 |
| --- | --- | --- | --- |
| 测试用户 | 200 | `1001..1200`，`stress_user_*` | 测试密码 `K6Pass12345` |
| 视频 | 2,000 | `5001..7000`，`stress_video_*` | 分布到 200 个作者、不同创建时间，点赞数 3～6、热度 9～114 |
| 视频标签 | 4,000 | `stress_tag_0..9` | 每条视频 2 个标签 |
| 关注关系 | 2,000 | 测试用户之间 | 每个用户关注 10 个博主，供关注流使用 |
| 点赞 | 10,000 | `likes` | 每个测试用户 50 条，`(user_id, video_id)` 不重复 |
| 评论 | 3,000 | `10001..13000` | 2,400 条顶级评论 + 600 条回复 |
| 通知 | 3,000 | `20001..23000` | like / comment / follow 各 1,000 条 |
| 私信 | 1,000 | `30001..31000` | 100 个会话，每个 10 条消息 |

已生成的本地文件（位于 `.local/`，已加入本机 `.git/info/exclude`，不会提交）：

| 文件 | 说明 |
| --- | --- |
| `.local/seed-summary.json` | 数据范围、数量、样例行 ID、标签名 |
| `.local/tokens.json` | 200 个测试用户的离线 JWT，当前有效期 24 小时 |
| `.local/feedsystem-before-stress.sql` | 灌入测试数据前的数据库快照 |
| `.local/seed-stress.sql` | 本次生成并执行的完整 SQL（排查/重放用） |

重新准备数据和 token：

```bash
# 重建测试数据（会先删除 1001..1200 / 5001..7000 等测试数据段再插入）
python3 test/overall-stress-testing/scripts/seed_stress_data.py

# token 过期后重新生成（默认 24h，可用 --ttl-hours 调整）
python3 test/overall-stress-testing/scripts/generate_tokens.py
```

**token 池的两种准备方式：**

- 少量用户：提前通过登录接口获取 token（每个测试账号在不同分钟窗口内分批登录，避免触发 10 次/分钟的 IP 限制）；也可以复用锁压测已经用过的 `K6_TOKEN` 方式。
- 大量用户：直接从测试数据库拿到 userID，用 `.env.docker` 中的 `JWT_SECRET` 离线生成 HS256 token。token claims 必须与服务端一致：`user_id`、`user_name`、`iss=feedsystem`、`iat`、`exp`；不要提交 token 或密钥到仓库，建议把 token 文件放在仓库外或加入本机 `.gitignore`。

> 已通过接口验证种子数据可用：`/api/user/profile`、`/api/video/5001`、`/api/feed/listByFollowing`、`/api/comment/list`、`/api/notification/list`、`/api/message/sessions`、`/api/message/history`、`/api/feed/list` 均返回 200。

**token 池规模原则：**

- `/api/feed/listByFollowing` 每用户 120 次/分钟（2 req/s）；例如目标 60 req/s 至少需要 30 个用户，建议准备 2 倍余量。
- 点赞/取消、评论发布/删除每用户 30 次/分钟（0.5 req/s）；例如目标 30 req/s 至少需要 60 个用户，且请求要按用户轮转。
- 公开 Feed 不要用超大 token 池绕过 IP 限额来假装容量测试；它的限流 key 始终是 IP。

### 2.3 测试前基线快照与清理策略

**基线快照** = 在压测开始前把当前数据库/环境备份一份。压测会产生点赞、评论、通知、私信等脏数据，如果测完想恢复到测试前的样子，就用快照还原。它相当于“撤销键”，不做也可以靠删测试数据清理，但有快照更保险。

**清理** = 每轮压测前把上一轮产生的数据和临时状态清掉，避免上一轮的点赞数、缓存、队列积压影响下一轮结果。例如上一轮写了 10 万条评论，不清理就测下一轮，MySQL 数据量和分页结果都会变，两轮结果没法比较。

本次灌入测试数据之前已经做了一份快照：

```text
test/overall-stress-testing/.local/feedsystem-before-stress.sql
```

需要恢复时可执行（注意：会覆盖当前数据库，仅在确认要回到测试前状态时使用）：

```bash
docker compose exec -T mysql mysql -uroot -p123456 feedsystem < test/overall-stress-testing/.local/feedsystem-before-stress.sql
```

当前数据准备的清理方式有两种：

- **只清理压测专用数据**：重新运行 `seed_stress_data.py`，它会先删除 `1001..1200` 用户、`5001..7000` 视频、`10001..13000` 评论等测试数据段再重建；测试结束后如果不需要保留数据，也可以按这些 ID 段/前缀删除。不会影响原有用户（如 admin、k6_stress_user）和原有视频。
- **恢复到测试前状态**：用上面的 SQL 快照覆盖数据库；上传测试产生的 `backend/assets/upload/` 文件需要另外手动删除；测试环境允许时也可以清空 Redis 缓存（`FLUSHDB` 会同时清掉限流计数和 SSE ticket，必须在无流量时做）。

压测过程中额外产生的数据（点赞/评论/私信等）通常落在测试用户/测试视频范围内，测试后可以按测试前缀清理，或在下一轮开始前重跑种子脚本恢复固定基线。每轮开始前还要确认没有残留的 k6 进程、SSE 长连接和 RabbitMQ 消费积压。

**不要随意执行 `docker compose down -v`**：它会删除 MySQL/Redis/RabbitMQ 数据卷，影响的是全部本地数据，不只是压测数据。

### 2.4 可观测性准备

项目没有内置 Prometheus `/metrics`，所以压测时需要采集四类东西，**日志只是其中一类**：

1. **k6 结果**：客户端看到的吞吐、p50/p95/p99、错误码；
2. **容器资源**：`docker stats`，判断是 API、Worker、MySQL、Redis 还是 RabbitMQ 先到瓶颈；
3. **队列状态**：RabbitMQ 队列深度/unacked/consumers/DLX，判断异步写有没有积压；
4. **日志与数据库/Redis 快照**：日志用于定位报错；DB/Redis 查询用于确认最终一致性并计算新增数据量。

#### 日志可以直接重定向到文件吗？

可以。普通文件重定向完全够用，注意把 `stderr` 也合并进去，并加时间戳，测试结束后方便和 k6 结果对照：

```bash
mkdir -p test/overall-stress-testing/results

# 方式一：压测开始前开始持续收集，测试结束后 Ctrl-C 或 kill 掉后台进程
docker compose logs -f -t backend-api backend-worker \
  > test/overall-stress-testing/results/logs-$(date +%Y%m%d-%H%M%S).log 2>&1 &

# 方式二：忘记实时收集时，压测结束后按时间范围导出
docker compose logs -t --since "2026-12-28T21:35:00" \
  backend-api backend-worker \
  > test/overall-stress-testing/results/logs-after-run.log 2>&1
```

日志文件只记录应用日志，不能替代容器资源和 RabbitMQ 队列数据。如果要同时保存这些指标，可以用类似的循环重定向：

```bash
# 每 2 秒采一次容器资源（后台运行，结束后 kill）
(while true; do
   date '+%F %T'
   docker stats --no-stream --format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.BlockIO}}\t{{.NetIO}}'
   sleep 2
 done) > test/overall-stress-testing/results/docker-stats.log 2>&1 &

# 每 5 秒采一次 RabbitMQ 业务队列和 DLX 队列（需要 jq）
(while true; do
   echo "=== $(date '+%F %T')"
   for q in like.events comment.events like.events.dlx comment.events.dlx; do
     echo "--- $q"
     curl -s -u admin:password123 "http://localhost:15672/api/queues/%2F/$q" \
       | jq -c '{name, messages_ready, messages_unacknowledged, consumers}'
   done
   sleep 5
 done) > test/overall-stress-testing/results/rabbitmq-queues.log 2>&1 &
```

停止后台采集：

```bash
jobs                 # 查看后台任务编号
kill %1 %2 %3        # 按实际编号结束；或者记录 PID 后 kill <PID>
```

MySQL 和 Redis 的状态可以在压测前后各保存一份，也可以测试结束后查询一次：

```bash
# Redis 命中、命令、内存信息
docker compose exec -T redis redis-cli -a 123456 INFO stats > test/overall-stress-testing/results/redis-stats.txt
docker compose exec -T redis redis-cli -a 123456 INFO memory >> test/overall-stress-testing/results/redis-stats.txt

# MySQL 连接数与线程状态
docker compose exec -T mysql mysql -uroot -p123456 feedsystem \
  -e "SHOW GLOBAL STATUS LIKE 'Threads_connected'; SHOW PROCESSLIST;" \
  > test/overall-stress-testing/results/mysql-status.txt

# RabbitMQ 管理台也可以直接看：http://localhost:15672（admin / password123）
```

> 注意：持续重定向会持续写磁盘；9.6G 对几十秒到几分钟的 HTTP 压测足够，但不要长期挂后台采集，测试结束后记得停止进程并检查 `results/` 大小。

### 2.5 压测目标与验收阈值模板

在测试前填写下表，不要压完再定标准。阈值按场景分别设定，示例仅给出写法：

| 场景 | 目标吞吐 / 负载 | p95 目标 | p99 目标 | 错误率口径 | 其他通过条件 |
| --- | --- | --- | --- | --- | --- |
| 读链路（热缓存） | 例如：____ req/s | ____ ms | ____ ms | 5xx + 网络错误，非预期业务失败 = 0 | 429 = 0（容量场景） |
| 读链路（冷缓存） | 例如：____ req/s | ____ ms | ____ ms | 同上 | 缓存恢复后命中率回升 |
| 异步写链路 | 例如：____ req/s | ____ ms | ____ ms | 同上 | 压测结束后队列归零、DLQ = 0、数据一致 |
| 混合用户旅程 | 例如：____ iterations/s | ____ ms | ____ ms | 同上 | 无明显队列长期积压 |
| SSE | 例如：____ 并发连接 | 消息到达 p95 ____ ms | 消息到达 p99 ____ ms | 连接失败率 < ____% | 触发消息无丢失，断开后资源回收 |

开始压测前还要约定 **止损条件**，出现以下情况立即停止并记录现场，不要继续加 VU：

- 非预期错误率明显超过阈值（例如 > 5%）；
- API/Worker 大量 panic 或容器重启；
- RabbitMQ 队列持续增长且消费停滞，或 DLQ 出现消息；
- 磁盘、MySQL 或 Redis 内存接近上限；
- 出现 502/504 大面积超时且确认不是 Nginx DNS 缓存问题。

---

## 3. 如何测试

### 3.1 一键运行（推荐）

统一入口脚本是 [`scripts/run_all.sh`](scripts/run_all.sh)，直接执行即可自动完成：恢复基线快照 → 准备测试数据与 token → 清理压测相关 Redis 状态 → 后台采集日志/容器资源/RabbitMQ 队列 → 多阶段压测 → 等待队列追平 → 输出汇总表。

```bash
bash test/overall-stress-testing/scripts/run_all.sh
```

默认流程（总共约 2～3 分钟）：

1. 检查全栈健康（失败时自动尝试重启 nginx 并重试）；
2. 把当前数据库备份到 `results/run-<时间>/feedsystem-before-run.sql`；
3. 恢复 `.local/feedsystem-before-stress.sql` 基线快照，执行 `seed_stress_data.py`、`generate_tokens.py`、`reset_redis_stress.py`；
4. 启动后台采集：`logs.log`、`docker-stats.log`、`rabbitmq-queues.log`；
5. 多阶段压测：
   - 读链路热缓存：VUS `5 / 10 / 20`，每阶段 15s；
   - 读链路冷缓存：清掉压测相关缓存后 VUS `10`，15s；
   - 异步写链路：`like + comment` 到达率 `5 / 10 / 20 req/s`，每阶段 15s，阶段间等待 `like.events` / `comment.events` 消费归零并检查 DLQ；
   - 混合用户旅程：到达率 `10 / 20 / 40 iterations/s`，每阶段 15s，同样等待队列追平；
6. 保存 Redis/MySQL/队列最终快照，停止采集并打印汇总表（`summary.tsv`）。

结果目录 `test/overall-stress-testing/results/run-<时间>/`，包含：

- `summary.tsv`：各阶段请求数、RPS、p50/p95/p99、非预期错误率、429 比例；
- `<stage>.json` / `<stage>.txt`：k6 每阶段 summary 与日志；
- `logs.log`：backend-api / backend-worker 全量日志；
- `docker-stats.log`：容器 CPU/内存/IO/网络采样；
- `rabbitmq-queues.log`：业务队列与 DLX 队列采样；
- `rabbitmq-final.txt`、`db-counts.txt`、`redis-stats.txt`、`mysql-status.txt`：最终状态快照；
- `feedsystem-before-run.sql`：本次运行前数据库备份。

如需调整阶段参数，可用环境变量覆盖：

```bash
STAGE_DURATION=20s \
READ_VUS_STAGES="5 10 20" \
WRITE_RATE_STAGES="5 10 20" \
MIXED_RATE_STAGES="10 20 40" \
bash test/overall-stress-testing/scripts/run_all.sh

# 不恢复最初快照，只在当前库上重建 stress_ 测试数据
RESET_DB=0 bash test/overall-stress-testing/scripts/run_all.sh

# 跳过冷缓存读阶段
SKIP_COLD=1 bash test/overall-stress-testing/scripts/run_all.sh
```

> 脚本默认会恢复 `.local/feedsystem-before-stress.sql`（会覆盖当前测试库，但恢复前已自动备份当前数据库）；如果不想覆盖，请用 `RESET_DB=0`。脚本只清理压测相关 Redis key 和 `ratelimit:*`，不会清 `refresh_token`/`blacklist_token`。

### 3.2 总体执行顺序

```text
重置基线数据 + 预热/健康检查
        ↓
冒烟（小 VU，短时间）：确认脚本、token、限流、状态码都符合预期
        ↓
读链路（热缓存）→ 读链路（冷缓存）
        ↓
异步写链路（压测中监控 MQ，压后等待消费追平并校验一致性）
        ↓
混合用户旅程（读 + 写按比例）
        ↓
SSE 专项（独立执行，不与前面的 HTTP 压测并行）
        ↓
限流/上传/故障降级专项（按需）
        ↓
保存原始结果、整理报告、恢复环境
```

每轮都要记录开始/结束时间、参数和原始输出。k6 结果统一放在 `test/overall-stress-testing/results/`，文件名包含场景、缓存状态、VU/到达率、时长，例如 `read-warm-v50-30s.json`。

### 3.3 压测脚本规划

当前已落地的脚本：

| 脚本 | 用途 | 主要参数 |
| --- | --- | --- |
| `scripts/run_all.sh` | 一键执行：备份/恢复、造数、采集、多阶段压测、汇总 | 见 3.1 节环境变量 |
| `scripts/common.js` | 加载 token 池、公共请求/状态分类指标、确定性哈希 | `BASE_URL`、`TOKENS_FILE` |
| `scripts/read_mix.js` | 读链路混合：详情、评论列表、关注流、通知、消息、资料 | `VUS`、`DURATION` |
| `scripts/write_mix.js` | 异步写链路：点赞 + 评论发布 | `RATE`（req/s）、`DURATION`、`PAIR_SLOT` |
| `scripts/mixed_journey.js` | 混合用户旅程：浏览 → 详情/评论 → 点赞/评论 → 通知 | `RATE`（iterations/s）、`DURATION`、`PAIR_SLOT` |
| `scripts/seed_stress_data.py` | 生成测试用户、视频、关系、通知/私信等基础数据 | 固定 ID 段、可重复执行 |
| `scripts/generate_tokens.py` | 为 200 个测试用户生成离线 JWT token 池 | `--ttl-hours`，输出 `.local/tokens.json` |
| `scripts/reset_redis_stress.py` | 清理压测相关 Redis 缓存/限流 key | 不清已有登录 session |

SSE 连接与推送验证尚未纳入一键脚本，后续可单独实现探针后再接入。

**不要在脚本里循环调用注册/登录接口**；统一使用准备阶段生成的 token 池。不要把 token、密码或 `.env.docker` 内容写进脚本后提交。

### 3.4 分场景执行方法

#### 场景 0：冒烟与基础校验

先用 1～2 个 VU、5～10 秒跑最小流量，检查：

- `/api/healthz` 通过；
- token 有效（无 401）；
- 没有意外 429；
- 业务响应码符合预期（统一响应结构里的 `code` 与 HTTP 状态码都检查）；
- 写接口触发的 MQ 消息能被 Worker 消费，队列最终归零。

```bash
# 示例：脚本落地后替换 <scenario>.js
k6 run -e VUS=1 -e DURATION=5s \
  --summary-export=test/overall-stress-testing/results/smoke.json \
  test/overall-stress-testing/scripts/<scenario>.js
```

#### 场景 1：读链路（热缓存与冷缓存）

1. **热缓存**：先对代表性接口做少量预热请求，让详情、Feed、用户信息进入缓存，再开始统计。
2. 读混合建议覆盖：
   - `GET /api/video/:id`（详情，缓存 + DB 回源）；
   - `GET /api/comment/list?video_id=...`（评论列表）；
   - `GET /api/feed/listByFollowing`（需 token，按 userID 限流，注意 token 池）；
   - `GET /api/notification/list`、`GET /api/message/sessions`、`GET /api/message/history`；
   - `GET /api/video/list`（分页）。
3. 分阶段加并发，例如先 `VUS=10/30/50` 各跑短时间，找到错误率和 p95 明显上升的拐点，再用拐点附近的值跑 3～5 分钟稳态。
4. **冷缓存**：单独一轮，清空测试 Redis 后重新开始（不要在已有流量时清），观察首波请求回源 MySQL 的延迟、MySQL 连接/CPU 是否成为瓶颈，以及缓存恢复速度。
5. 公开 Feed（`/api/feed/list` 等）如需验证，单独做低速率/限流正确性测试；由于本机 IP 共享 120 次/分钟额度，不把它当高吞吐容量接口。

**判定**：容量场景应无 5xx/网络错误、无 429（除非专门测限流）；记录 p50/p95/p99、实际 RPS、Redis 命中率和 MySQL 使用情况。冷缓存 p95 通常高于热缓存，报告中必须分别列出，不能合并平均。

#### 场景 2：异步写链路

1. 选择写路径并明确状态：
   - 点赞：为每个迭代分配互不重复的 `(user_id, video_id)`，或确保上一轮事件已被 Worker 消费后再切换状态；
   - 评论：使用带测试前缀的合法内容，避免超过 30 次/分钟/用户；如需做 `comment/delete`，提前准备真实评论 ID；
   - 关注/私信：如纳入同一轮，注意关注是幂等的，不能对同一对关系重复计数；私信内容用固定测试前缀，便于清理。
2. 压测过程中至少每 5～10 秒记录一次 `like.events`、`comment.events` 的 Ready/Unacked/Consumers，以及 `*.dlx` 队列。
3. 停止发压后不要立刻清数据；等待 Worker 消费追平：
   - 业务队列 Ready = 0，Unacked 回到 0；
   - Worker 日志无持续消费失败/死信；
   - DLQ 消息数 = 0；
4. 校验最终一致性：对比本轮成功请求量与数据库新增点赞/评论行数、视频/评论缓存计数、通知表记录（通知允许有设计上的去重/状态机规则，按实际业务预期核对）；必要时抽样查询详情接口确认读到的计数已更新。

**判定**：HTTP p95 只代表入队耗时；真正的容量上限取“不造成持续队列积压的最大写入速率”。如果 API 很快但队列持续上涨，应降低速率或定位 Worker/DB 瓶颈后重测。

#### 场景 3：混合用户旅程

按接近真实用户行为的比例把读、写组合起来，例如：

- 60%～70%：视频详情、评论列表、关注流等读请求；
- 15%～25%：点赞/取消点赞、评论发布；
- 5%～10%：关注/私信；
- 可选：通知列表/未读数查询。

使用 `ramping-arrival-rate` 或 `ramping-vus` 分阶段：预热（低负载）→ 爬坡 → 稳态 3～5 分钟 → 降载。每一阶段都关联记录 MQ 队列和容器资源；若稳态期间队列持续增长，说明混合流量中写消费能力不足，报告应明确标出。

#### 场景 4：SSE 长连接与实时推送

1. 为每个测试接收用户调用 `POST /api/sse/ticket` 获取一次性 ticket，然后连接 `GET http://localhost/sse?ticket=...`，保持长连接并记录连接建立成功率。
2. 另用一小批用户通过点赞/评论/私信触发事件，验证接收端能收到对应消息且内容正确；统计从触发到收到消息的延迟、丢失数、断线数。
3. 压测中观察 `backend-api` 的内存、CPU、文件描述符和 Nginx 连接数；结束后关闭所有连接，确认服务端连接和 goroutine 能回收、无持续增长的资源占用。
4. SSE 场景独立运行，不要和 `read_mix.js` 并发跑，否则连接数和 HTTP 吞吐互相干扰，结果无法归因。

#### 场景 5：限流、上传与故障降级（按需）

- **限流验证**：对单个用户/IP 快速发超过阈值的请求，确认返回 429 且 key 维度符合预期（例如公开 Feed 四个接口共享 IP 额度，点赞/取消共享每用户额度）。这一轮允许 429，不纳入容量基线。
- **上传**：视频直传/分片会受磁盘 IO、文件大小和每用户每分钟 5 次限制，单独使用小文件/单分片验证；分片锁的竞争对比继续使用 `test/stress/lock_e2e.js`，避免在整体压测中反复写大文件。
- **故障降级**：在完成正常基线后，分别停 Redis、停 RabbitMQ 或停 Worker，观察降级路径和恢复后的队列/数据；这类测试会改变中间件状态，必须在独立测试轮次执行并记录恢复步骤。

### 3.5 资源采集与测试记录

每轮测试建议至少保留：

- k6 `--summary-export` JSON 和终端输出（包含阈值结果、自定义业务指标）；
- 测试参数（脚本、VUS/到达率、持续时间、是否预热、缓存冷热、用户池规模）；
- `docker stats --no-stream` 的峰值/稳态采样；
- 压测中/后的 RabbitMQ 队列统计与 DLQ 数；
- 测试期间关键日志错误摘要；
- 压测前后数据量差异与一致性校验结果；
- 结论：实际吞吐、p50/p95/p99、是否通过阈值、首要瓶颈（CPU/磁盘/MySQL/Redis/MQ/Worker 消费）、是否可继续加压或需要优化。

建议原始文件统一存放到 `test/overall-stress-testing/results/`，最终分析报告写入 `backend/docs/` 下对应目录，并在报告中注明硬件环境（虚拟机/物理机、CPU、内存）和镜像提交号，避免脱离环境解读数字。

### 3.6 结束后的清理与恢复

1. 确认所有 k6 进程、SSE 连接、后台采集脚本已结束。
2. 停止发压后等待队列消费追平，记录最终队列状态和 DLQ。
3. 按 2.3 节的基线快照恢复测试数据库和上传目录；测试环境允许时再清空 Redis 测试缓存。
4. 若测试过程中切换过锁后端或叠加过 `docker-compose.etcd.yml`，恢复正常配置后重启 Nginx，并再次确认：

   ```bash
   curl -fsS http://localhost/api/healthz
   docker compose logs --tail=50 backend-api | grep "locker initialized"
   ```
