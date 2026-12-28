# 项目级整体压测分析报告

> 数据来源：
> - 压测结果目录：`test/overall-stress-testing/results/run-20261228-222848/`
> - 压测章程与脚本：`test/overall-stress-testing/README.md`、`test/overall-stress-testing/scripts/`
> - 关键原始文件：`summary.tsv`、各阶段 `*.json` / `*.txt`、`logs.log`、`docker-stats.log`、`rabbitmq-queues.log`、`redis-stats.txt`、`mysql-status.txt`、`db-counts.txt`
>
> 测试时间：2026-12-28 22:28～22:32（UTC+8）
>
> 被测基线：分支 `feat/overall-stress-testing`（基线提交 `d9af73d`，工作区包含本轮 Nginx keepalive 修复）
>
> 结论先行：在单台 4 vCPU VMware 虚拟机的全栈 Docker Compose 环境下，读链路在 20 VU 达到 `1,129.19 req/s`，p95 为 `81.73 ms`、p99 为 `110.27 ms`；冷缓存 10 VU 为 `911.86 req/s`，与热缓存 10 VU 的 `996.30 req/s` 相差 `8.5%`。读性能在 10～20 VU 进入明显饱和区：VU 翻倍后吞吐仅提升 `13.3%`，p95 却上升 `86.6%`，瓶颈主要在 MySQL 与 `backend-api` 的 CPU，最慢接口是 `GET /feed/listByFollowing`。异步写（点赞/评论）在 `5/10/20 req/s` 下 p95 始终低于 `9 ms`，RabbitMQ 队列瞬时最多积压 1 条、DLQ 为 0，最终数据库增量与压测发送量完全一致。所有阶段非预期错误率与 429 均为 `0%`。

---

## 1. 测试环境与方法

### 1.1 测试环境

| 项目 | 配置 |
| --- | --- |
| CPU | AMD Ryzen 7 7840H，4 vCPU（VMware 虚拟机，单核性能与磁盘 IO 受虚拟化影响） |
| 内存 | 7.7 GiB |
| OS / Arch | Linux / x86_64 |
| 部署方式 | Docker Compose，单机部署 nginx、backend-api、backend-worker、mysql、redis、rabbitmq |
| Nginx | `nginx:1.31.8`，`/api/` 通过 `upstream backend_api` + `keepalive 64` 复用后端连接，动态 DNS `resolve` |
| MySQL | `mysql:8.0` |
| Redis | `redis:7-alpine`，开启 AOF |
| RabbitMQ | `rabbitmq:3-management`，业务队列 `like.events`、`comment.events` 及对应 DLX |
| 分布式锁 | `.env.docker` 中 `LOCK_BACKEND=redis` |
| 压测入口 | `http://localhost/api`，所有请求经 Nginx 反向代理 |
| 压测工具 | k6 v2.4.0（与所有服务同机运行） |

### 1.2 测试数据与隔离

压测前由 `seed_stress_data.py` 生成固定测试数据，由 `generate_tokens.py` 离线生成 200 个 JWT（TTL 24h）。每轮 `run_all.sh` 开始前会恢复基线数据库快照、重新灌入测试数据并清理压测相关 Redis key，保证每轮数据状态一致。

| 数据 | 规模 | ID / 前缀 |
| --- | --- | --- |
| 测试用户 | 200 | `1001..1200`，`stress_user_*` |
| 测试视频 | 2,000 | `5001..7000`，`stress_video_*` |
| 视频标签 | 4,000 | `stress_tag_0..9`，每条视频 2 个标签 |
| 关注关系 | 2,000 | 每个测试用户关注 10 个博主 |
| 初始点赞 | 10,000 | 每个测试用户 50 条，`(user_id, video_id)` 不重复 |
| 初始评论 | 3,000 | `10001..13000`，2,400 条顶级评论 + 600 条回复 |
| 初始通知 | 3,000 | `20001..23000`，like / comment / follow 各 1,000 条 |
| 初始私信 | 1,000 | `30001..31000`，100 个会话 × 10 条 |

Redis 冷缓存阶段通过 `reset_redis_stress.py` 清理全部 `ratelimit:*`、`video:videos`、通知锁及 MQ 幂等类 key（`mq:like_event_id:*`、`mq_comment_event_id:*`），以及测试 ID 段对应的详情、评论数、点赞集合、未读数、会话、关注关系缓存。本轮日志记录冷缓存重置共 `scanned=9325，matched=9302，deleted=9302`，未执行整库 `FLUSHDB`，不会清除已有登录态 token。

### 1.3 压测场景配置

所有阶段统一使用 15s 时长（smoke 为 5s），每个阶段单独运行一次。

| 阶段 | 脚本 | 执行器 / 负载 | 说明 |
| --- | --- | --- | --- |
| `00-smoke-read` | `read_mix.js` | `constant-vus`，2 VU，5s | 启动前冒烟，验证入口、token 与读接口可用 |
| `read-warm-v5/v10/v20` | `read_mix.js` | `constant-vus`，5 / 10 / 20 VU，各 15s | 热缓存读扩展性 |
| `read-cold-v10` | `read_mix.js` | `constant-vus`，10 VU，15s | 在两轮热读之后清理 Redis 测试 key 再测冷缓存读 |
| `write-r5/r10/r20` | `write_mix.js` | `constant-arrival-rate`，5 / 10 / 20 req/s，各 15s | 50% 点赞、50% 评论，每个请求一次异步写 |
| `mixed-r10/r20/r40` | `mixed_journey.js` | `constant-arrival-rate`，10 / 20 / 40 iterations/s，各 15s | 每次迭代顺序执行 5 个请求，约 50 / 100 / 200 HTTP req/s |

读混合场景的 7 个接口及权重：

| 接口 | 权重 |
| --- | ---: |
| `GET /api/video/:id` | 30% |
| `GET /api/comment/list` | 20% |
| `GET /api/notification/list` | 15% |
| `GET /api/feed/listByFollowing` | 10% |
| `GET /api/message/history` | 10% |
| `GET /api/user/profile` | 10% |
| `GET /api/message/sessions` | 5% |

混合旅程每次迭代包含：

```text
GET /api/feed/listByFollowing
  -> GET /api/video/:id
  -> GET /api/comment/list
  -> POST /api/like/like 或 POST /api/comment/publish（50% / 50%）
  -> GET /api/notification/list
```

每次迭代的 5 个请求都计入 `http_reqs`，因此 `mixed-r40` 的 HTTP 请求率约为 `200 req/s`，其中写请求约 `40 req/s`。

### 1.4 观测指标与判定口径

- k6 自定义指标：
  - `biz_ok`：HTTP 200 且业务响应 `code=200`；
  - `biz_unexpected`：除 200 业务成功、400/401 预期业务/鉴权响应、429 限流以外的响应，作为非预期错误率；
  - `biz_rate_limited`：单独统计 429；
  - 分接口/分步骤的 `Trend` 指标：`read_*_duration`、`write_like_duration`、`write_comment_duration`、`journey_*_duration`。
- 每个阶段通过阈值：`biz_unexpected rate<0.01` 且 `biz_rate_limited rate<0.01`。
- 服务端观测：每 2～5 秒采集一次 `docker stats`；每 5 秒轮询 RabbitMQ 四个队列的 ready / unacked / consumers；压测后保存 DB 计数与 Redis info。
- 本轮共发送 HTTP 请求 `64,112` 次，`biz_ok=64,112`，非预期错误 `0`，429 `0`。

---

## 2. 整体结果

| 阶段 | 请求数 | 吞吐 (req/s) | avg (ms) | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) | 非预期% | 429% |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `00-smoke-read` | 1,658 | 331.33 | 5.78 | 3.61 | 22.15 | 28.55 | 61.30 | 0% | 0% |
| `read-warm-v5` | 11,027 | 734.18 | 6.62 | 3.77 | 26.46 | 35.00 | 69.53 | 0% | 0% |
| `read-warm-v10` | 14,965 | 996.30 | 9.86 | 5.44 | 43.79 | 57.73 | 104.81 | 0% | 0% |
| `read-warm-v20` | 16,973 | 1,129.19 | 17.51 | 9.39 | 81.73 | 110.27 | 184.00 | 0% | 0% |
| `read-cold-v10` | 13,701 | 911.86 | 10.78 | 6.06 | 43.76 | 56.66 | 88.56 | 0% | 0% |
| `write-r5` | 76 | 5.06 | 5.27 | 4.54 | 8.30 | 8.79 | 8.82 | 0% | 0% |
| `write-r10` | 151 | 10.06 | 5.36 | 5.40 | 8.79 | 10.22 | 11.18 | 0% | 0% |
| `write-r20` | 301 | 20.05 | 5.18 | 5.60 | 8.05 | 8.94 | 9.57 | 0% | 0% |
| `mixed-r10` | 750 | 50.00 | 7.16 | 3.55 | 24.74 | 26.94 | 45.21 | 0% | 0% |
| `mixed-r20` | 1,505 | 100.19 | 6.67 | 3.23 | 23.13 | 25.11 | 28.70 | 0% | 0% |
| `mixed-r40` | 3,005 | 200.01 | 6.32 | 3.34 | 20.63 | 23.21 | 33.02 | 0% | 0% |

说明：`mixed-r10/r20/r40` 的 `req/s` 是迭代内 5 个 HTTP 请求合计后的实际请求率；其迭代到达率分别是 10 / 20 / 40 次/秒。

---

## 3. 读链路分析

### 3.1 热缓存扩展性：10～20 VU 已达到单机瓶颈

| 指标 | v5 | v10 | v20 |
| --- | ---: | ---: | ---: |
| 吞吐 (req/s) | 734.18 | 996.30 | 1,129.19 |
| avg (ms) | 6.62 | 9.86 | 17.51 |
| p50 (ms) | 3.77 | 5.44 | 9.39 |
| p95 (ms) | 26.46 | 43.79 | 81.73 |
| p99 (ms) | 35.00 | 57.73 | 110.27 |
| max (ms) | 69.53 | 104.81 | 184.00 |

- 从 5 VU 到 10 VU，吞吐提升 `35.7%`，p95 从 `26.46 ms` 上升至 `43.79 ms`，仍有明显扩展收益；
- 从 10 VU 到 20 VU，吞吐仅提升 `13.3%`，p95 却从 `43.79 ms` 上升到 `81.73 ms`（+86.6%），p99 从 `57.73 ms` 上升到 `110.27 ms`（+91.0%），进入明显的边际收益递减区；
- 用 Little's Law 校验：`VU ≈ 吞吐 × 平均耗时`：
  - v5：`734.18 × 6.62ms ≈ 4.86`，接近 5 VU；
  - v10：`996.30 × 9.86ms ≈ 9.82`，接近 10 VU；
  - v20：`1,129.19 × 17.51ms ≈ 19.77`，接近 20 VU；
  
  说明 k6 的并发闭环与端到端延迟统计相互吻合，结果内部一致。

综合判断：在这台 4 vCPU 虚拟机上，当前读链路的性能拐点大约在 **10～20 VU / 1,000～1,100 req/s** 之间；继续加 VU 主要放大排队延迟，吞吐收益有限。

### 3.2 分接口延迟：`feed/listByFollowing` 是主要尾部来源

各读接口的 p95 / p99（单位：ms）：

| 接口（权重） | v5 p95 | v10 p95 | v20 p95 | v20 p99 | cold-v10 p95 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `GET /feed/listByFollowing`（10%） | 39.22 | 63.52 | 119.01 | 139.12 | 61.77 |
| `GET /video/:id`（30%） | 11.16 | 14.70 | 26.05 | 37.85 | 18.06 |
| `GET /comment/list`（20%） | 5.68 | 8.09 | 14.50 | 20.12 | 9.11 |
| `GET /notification/list`（15%） | 4.64 | 7.39 | 13.42 | 19.32 | 7.14 |
| `GET /message/history`（10%） | 4.59 | 7.37 | 13.40 | 18.61 | 7.13 |
| `GET /message/sessions`（5%） | 6.36 | 8.28 | 15.39 | 21.03 | 9.51 |
| `GET /user/profile`（10%） | 4.23 | 6.94 | 12.73 | 16.90 | 6.63 |

v20 阶段各接口的均值 / p95 / p99（单位：ms）：

| 接口 | avg | p95 | p99 |
| --- | ---: | ---: | ---: |
| `GET /feed/listByFollowing` | 85.02 | 119.01 | 139.12 |
| `GET /video/:id` | 15.30 | 26.05 | 37.85 |
| `GET /comment/list` | 8.04 | 14.50 | 20.12 |
| `GET /notification/list` | 7.33 | 13.42 | 19.32 |
| `GET /message/history` | 7.11 | 13.40 | 18.61 |
| `GET /message/sessions` | 8.44 | 15.39 | 21.03 |
| `GET /user/profile` | 6.95 | 12.73 | 16.90 |

观察：

1. `GET /feed/listByFollowing` 虽然只占读请求的 10%，但每次耗时约为其他接口的 3～6 倍，v20 下 p95 达到 `119.01 ms`，明显高于整体 p95 `81.73 ms`，是读完整体尾延迟的主要贡献者；
2. `GET /video/:id` 占请求的 30%，并且需要处理详情缓存、点赞关系，延迟仅次于关注流；其 p95 从 v5 的 `11.16 ms` 增长到 v20 的 `26.05 ms`；
3. 评论、通知、私信、用户资料这些接口在 v20 下 p95 仍在 `13～16 ms`，处于健康范围，说明热点主要集中在大列表/关注流查询；
4. 后续若要提升读吞吐或压低尾延迟，优先优化 `feed/listByFollowing` 的 SQL/索引、分页方式或增加关注流缓存/模板缓存，其次是视频详情的缓存命中与点赞状态查询。

### 3.3 冷缓存对比：缓存缺失主要影响视频详情，整体尾延迟影响有限

`read-warm-v10` 与 `read-cold-v10` 均为 10 VU、同权重读混合：

| 指标 | 热缓存 v10 | 冷缓存 v10 | 变化 |
| --- | ---: | ---: | ---: |
| 吞吐 (req/s) | 996.30 | 911.86 | -8.5% |
| avg (ms) | 9.86 | 10.78 | +9.4% |
| p50 (ms) | 5.44 | 6.06 | +11.4% |
| p95 (ms) | 43.79 | 43.76 | -0.1% |
| p99 (ms) | 57.73 | 56.66 | -1.9% |
| max (ms) | 104.81 | 88.56 | -15.5% |

- 冷缓存整体 p95/p99 与热缓存几乎一致，说明当前读混合的主要尾部由需要访问 MySQL 的 `feed/listByFollowing` 决定，缓存清空对整体尾延迟影响有限；
- 吞吐下降 `8.5%`、p50 上升 `11.4%`，主要体现在需要重新填充缓存的 `GET /video/:id`：
  - `GET /video/:id` avg 从 `8.72 ms` 上升到 `11.56 ms`（+32.6%），p50 从 `8.15 ms` 上升到 `11.06 ms`，p95 从 `14.70 ms` 上升到 `18.06 ms`（+22.9%）；
- 原因符合现有实现：详情缓存 miss 后需要获取分布式锁、回源 MySQL、回写缓存，期间并发请求会增加排队与额外 CPU 开销；本次 `reset_redis_stress.py` 清除了 9,302 个压测相关 key，属于可复现的冷缓存起点；
- 冷缓存 p95 没有上升，是因为冷缓存 v10 下 MySQL 平均 CPU 反而略低（约 73% vs 热读阶段约 100%），部分请求被缓存锁和回源路径分散，且 `feed` 查询仍占主导。

### 3.4 资源视角

`docker stats` 采样（约 2～5s 一次，Docker 中 `100%` 约等于 1 个 vCPU，本机共 4 vCPU；以下为阶段内近似均值/峰值）：

| 阶段 | backend-api CPU | backend-worker CPU | MySQL CPU | Redis CPU | Nginx CPU |
| --- | ---: | ---: | ---: | ---: | ---: |
| 热读（v5～v20） | 均值 74.0%，峰值 129.7% | ≈0% | 均值 99.6%，峰值 140.5% | 均值 22.2%，峰值 32.2% | 均值 11.7%，峰值 18.1% |
| 冷读（cold-v10） | 均值 72.3%，峰值 107.1% | 0.7%，峰值 3.6% | 均值 72.9%，峰值 133.6% | 均值 21.6%，峰值 32.6% | 均值 9.4%，峰值 13.6% |
| 异步写（r5～r20） | 均值 3.9%，峰值 9.3% | 均值 5.5%，峰值 15.0% | 均值 13.8%，峰值 28.5% | 均值 2.8%，峰值 6.8% | 均值 0.3%，峰值 0.8% |
| 混合旅程（r10～r40） | 均值 45.6%，峰值 92.9% | 均值 13.4%，峰值 27.4% | 均值 48.5%，峰值 91.4% | 均值 14.9%，峰值 28.2% | 均值 3.9%，峰值 7.8% |

> RabbitMQ 在纯读阶段的 CPU 偶发抖动主要来自 Erlang 统计/GC 采样，但此时没有业务写流量，读阶段不以 RabbitMQ 为瓶颈；异步写和混合阶段队列监控见第 4、5 节。

读阶段的资源占用指向两个主要瓶颈：

1. **MySQL 是读链路的第一瓶颈**：热读阶段 MySQL 平均 CPU 已接近 1 个 vCPU（约 99.6%），峰值达到 140.5%；在 20 VU 时吞吐只增长 13.3% 而 p95 接近翻倍，符合 MySQL 查询并发排队导致延迟放大的表现；
2. **backend-api 紧随其后**：平均约 74% vCPU、峰值约 130%，说明 Go 服务本身在高 RPS 下也有较大 CPU 压力（JSON 序列化、JWT 鉴权、缓存读写、锁逻辑等）；
3. **Redis 仍有余量**：平均 CPU 约 22%，峰值 32%，内存峰值约 15.9 MiB，未出现连接拒绝或淘汰，当前读压力下不是瓶颈；Nginx 经 keepalive 修复后 CPU 占用也较低（约 12% 均值）。

---

## 4. 异步写链路分析

### 4.1 点赞 / 评论写结果

| 阶段 | 吞吐 (req/s) | 总请求 | 总 avg (ms) | 总 p95 (ms) | 总 p99 (ms) | like avg / p95 (ms) | comment avg / p95 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `write-r5` | 5.06 | 76 | 5.27 | 8.30 | 8.79 | 7.36 / 8.72 | 3.40 / 4.49 |
| `write-r10` | 10.06 | 151 | 5.36 | 8.79 | 10.22 | 7.30 / 9.24 | 3.24 / 4.02 |
| `write-r20` | 20.05 | 301 | 5.18 | 8.05 | 8.94 | 6.96 / 8.50 | 3.12 / 3.82 |

观察：

- 5 → 20 req/s 范围内写接口延迟基本保持平稳：总 p95 约 `8～9 ms`，p99 约 `9～10 ms`，没有随写速率上升出现排队恶化；
- 点赞请求耗时约为评论的 2 倍（like avg 约 `7 ms` vs comment avg 约 `3.2 ms`），两者都只完成 API → RabbitMQ 的异步投递和必要的缓存/校验，真正落库与通知由 Worker 异步完成；
- 每个阶段结束后等待队列追平，全程 RabbitMQ 业务队列 `like.events`、`comment.events` 的 max pending（ready + unacked）仅为 `1` 条，DLQ 始终为 `0`；最终 `rabbitmq-final.txt` 中四个队列 ready / unacked / messages 全部为 0，消费者存在；
- 写阶段 Worker 平均 CPU 约 5.5%、峰值 15%，MySQL 平均 13.8%、峰值 28.5%，说明在当前 20 req/s 写负载下异步消费侧仍有充足余量；本轮数据不足以给出异步写链路的绝对容量上限；
- 所有写阶段 `429=0%`：200 个用户 token 轮转下，单用户点赞/评论速率远低于 `30 次/分钟` 的限流阈值；该结果验证的是正常容量路径，不是限流触发行为。

### 4.2 最终一致性核对

本轮所有写阶段（`write-r*`）与混合旅程写步骤（`mixed-r*`）实际发送量可由脚本哈希公式精确复现，并与压测后数据库统计逐项对齐：

| 数据 | 初始值 | 本轮新增 | 预期终值 | 数据库实际值 | 结果 |
| --- | ---: | ---: | ---: | ---: | --- |
| 点赞 `likes` | 10,000 | 822 | 10,822 | 10,822 | 一致 |
| 评论 `comments` | 3,000 | 758 | 3,758 | 3,758 | 一致 |
| 通知 `notifications` | 3,000 | 1,552 | 4,552 | 4,552 | 一致 |

通知增量拆分：

- 本轮共 822 次点赞 + 758 次评论 = 1,580 次互动；
- 其中 28 次是用户给自己视频点赞，按 `NotificationService` 业务规则被过滤，不生成通知；
- 因此预期新增通知 = `822 - 28 + 758 = 1,552` 条，与数据库实际增量完全一致。

这说明在本轮压力水平下：

- API 投递、RabbitMQ 消费、Worker 落库、通知生成与计数更新全部追平；
- 没有丢失消息、重复消费或漏写通知；
- Worker 队列无积压、DLQ 为 0，异步链路具备正确的最终一致性。

---

## 5. 混合用户旅程分析

`mixed_journey.js` 每个迭代顺序执行 5 个请求：关注流 → 视频详情 → 评论列表 → 点赞或评论 → 通知列表；迭代到达率为 10 / 20 / 40 次/秒，对应 HTTP 请求率约 50 / 100 / 200 req/s。

| 阶段 | 迭代率 (iter/s) | HTTP req/s | 迭代数 | 迭代 avg (ms) | 迭代 p95 (ms) | HTTP p95 (ms) | HTTP p99 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `mixed-r10` | 10 | 50.00 | 150 | 36.95 | 44.07 | 24.74 | 26.94 |
| `mixed-r20` | 20 | 100.19 | 301 | 34.57 | 41.69 | 23.13 | 25.11 |
| `mixed-r40` | 40 | 200.01 | 601 | 32.85 | 40.07 | 20.63 | 23.21 |

各步骤延迟（avg / p95，单位：ms）：

| 步骤 | mixed-r10 | mixed-r20 | mixed-r40 |
| --- | ---: | ---: | ---: |
| 关注流 `feed/listByFollowing` | 22.05 / 26.94 | 20.21 / 25.11 | 18.37 / 23.21 |
| 视频详情 `video/:id` | 4.99 / 6.80 | 4.40 / 6.06 | 4.35 / 6.35 |
| 评论列表 `comment/list` | 2.40 / 3.22 | 2.44 / 3.44 | 2.39 / 3.48 |
| 写步骤（like / comment） | 4.13 / 7.39 | 4.19 / 7.21 | 4.06 / 7.43 |
| 通知列表 `notification/list` | 2.23 / 3.24 | 2.11 / 2.99 | 2.43 / 3.61 |

观察：

1. 混合旅程中单次迭代耗时 33～37 ms 的主要组成是关注流 `feed/listByFollowing`（avg 18～22 ms），占比超过一半；其余步骤均在 2～5 ms；
2. 迭代率从 10 提升到 40 iter/s（HTTP 请求率从 50 提升到 200 req/s），HTTP p95 反而从 `24.74 ms` 下降到 `20.63 ms`，没有出现吞吐上升带来的延迟恶化，说明 200 req/s 混合流量仍未触及当前单机饱和点；
3. 写阶段与混合阶段合计产生 822 次点赞、758 条评论；最终队列与数据库均完全追平，说明读写混合时异步链路没有被读流量影响；
4. 混合阶段资源使用：`backend-api` 平均 CPU 45.6%、MySQL 48.5%、Worker 13.4%，均低于纯读 v20 阶段，说明该混合负载距离系统 CPU 瓶颈仍有较大空间。

---

## 6. 测试过程中的发现：Nginx 连接复用修复

本轮最终数据建立在 Nginx keepalive 修复之后，这里记录该问题和验证结论，避免后续复现时回退：

- 初次完整运行（`results/run-20261228-220916/`）中，`read-cold-v10` 有 `314 / 8,288`（`3.79%`）请求返回 `502 Bad Gateway`；
- Nginx 错误日志为：

  ```text
  connect() to 172.19.0.5:8080 failed (99: Address not available)
  ```

  后端日志在对应时间窗口没有异常。原因是原 `nginx.conf` 在 `/api/` 中使用变量形式的 `proxy_pass`（为动态 DNS），没有使用 upstream keepalive，导致每个请求都新建到后端的 TCP 连接；连续多阶段约 500+ req/s 的读请求在 Nginx 容器内累积 `TIME_WAIT`，耗尽临时端口（`ip_local_port_range = 32768..60999`）后连接返回 `EADDRNOTAVAIL`。
- 修复方式：在 `nginx.conf` 中增加 `upstream backend_api`，使用 `zone`、`server backend-api:8080 resolve`、`keepalive 64`，并在 `/api/`、`/sse`、`/static/`、`/swagger/` 中设置 `Connection ""`，保留 Docker DNS 动态刷新能力的同时复用 upstream 连接；
- 需要注意：`nginx.conf` 是单文件 bind mount，编辑器原子替换后 inode 变化，仅 `nginx -s reload` 仍会读取旧文件，需要执行：

  ```bash
  docker compose up -d --force-recreate nginx
  ```

- 修复前后参考：同环境初次运行的 `read-warm-v20` 为 `577.6 req/s`，修复后本轮为 `1,129.19 req/s`；同时本轮全部读阶段没有再出现 502。该对比受虚拟机波动影响，仅作为修复有效性的旁证，但连接复用对高并发读压测是必需的。

---

## 7. 瓶颈总结与优化建议

### 7.1 结论性判断

1. **读链路容量拐点约在 10～20 VU**：单机 20 VU 达到约 `1.13k req/s`，但 p95 从 v10 的 `43.79 ms` 升到 `81.73 ms`；再往上加并发大概率只会增加排队延迟，不会线性增加吞吐；
2. **MySQL 是第一瓶颈，backend-api CPU 是第二瓶颈**：热读阶段 MySQL 均值接近 1 核、峰值约 1.4 核，backend-api 均值约 0.74 核、峰值约 1.3 核；Redis、Nginx、Worker 均未饱和；
3. **`GET /api/feed/listByFollowing` 是读链路最慢接口**：v20 p95 `119.01 ms`，远高于其他接口的 13～26 ms，是整体 p95 的主要贡献者；
4. **冷缓存影响可控**：清空 9,302 个测试相关 Redis key 后，整体吞吐下降 8.5%，主要体现为视频详情 avg +32.6%、p95 +22.9%，整体 p95 基本不变；
5. **异步写链路在当前负载下非常稳定**：20 req/s 写 p95 < 10 ms，队列无积压、DLQ 0，最终 DB 数据与发送量逐条一致；当前测试尚未找到写链路瓶颈；
6. **混合旅程 200 HTTP req/s / 40 次迭代/s 仍有余量**：资源占用明显低于纯读 v20，说明读路径仍是当前整体容量上限的决定因素。

### 7.2 后续优化方向

1. **优化关注流查询**：重点检查 `GET /api/feed/listByFollowing` 的 SQL、索引与游标分页，考虑对关注流结果做短 TTL 缓存或按用户预生成；这是当前最直接的尾延迟优化点；
2. **降低 MySQL 读压力**：结合慢查询日志确认视频详情、关注流、评论列表的查询计划；如果继续提高读容量，需要考虑读写分离/只读副本或缓存更多列表结果；
3. **压测时关闭 DEBUG 日志**：本轮压测窗口内后端产生约 `101,636` 条 DEBUG 日志、`1,647` 条 INFO 日志，日志序列化与写入会消耗 CPU/磁盘，可能压低实测容量；正式容量测试建议切换到 INFO 级别；
4. **继续提升写压力以定位写链路拐点**：当前 20 req/s 远低于 200 个用户 × 30 次/分钟的限流上限，可增加用户池并提高 `WRITE_RATE_STAGES` / `MIXED_RATE_STAGES`，同时保持每个用户速率低于阈值，避免测到限流器；
5. **补充尚未覆盖的测试面**：
   - 公开 Feed 接口受单 IP `120 次/分钟` 限流约束，应单独做低速率正确性测试，不能和基于用户池的容量压测混在一起；
   - SSE 长连接、上传（含分片 fsync）、Redis/MQ 故障降级场景尚未纳入本轮；
   - 当前只测单机单实例，生产环境的水平扩展、负载均衡和 MySQL 主从切换需要独立验证；
6. **保留 Nginx keepalive 配置**：不要在后续重建/编辑 `nginx.conf` 后退回变量 `proxy_pass` 的无连接池写法，否则高并发读压测会再次因临时端口耗尽出现 502。

---

## 8. 测试局限

- **单机共享资源**：k6、Nginx、API、Worker、MySQL、Redis、RabbitMQ 全部运行在同一台 4 vCPU / 7.7 GiB VMware 虚拟机上，测量结果代表“整机可用容量”，绝对吞吐和延迟会低于独立物理机或分布式部署；
- **单轮采样**：每个阶段只运行一次 15s，没有多轮重复取中位数；虚拟机负载波动会影响单阶段具体数值，结论应优先看跨阶段趋势和量级；
- **DEBUG 日志开销**：压测窗口内 10 万余条 DEBUG 日志会引入额外 CPU/IO 开销，实测性能偏保守；
- **异步写负载较低**：写阶段最高 20 req/s、混合阶段最高约 40 写请求/s，未测到异步消费链路的容量上限；且压测刻意保持在每用户限流阈值以下，因此 `429` 恒为 0，限流器的正确性需要单独场景验证；
- **数据隔离范围**：冷缓存重置只清理压测相关 key 和限流 key，不是全库 `FLUSHDB`；种子数据为合成数据，视频/评论/关注关系分布与真实生产数据不同，分页与查询性能可能失真；
- **测试面未完全覆盖**：公开 Feed（IP 限流）、SSE、分片上传、故障降级、长时间稳定性（soak）、多实例水平扩展均未在本轮报告中覆盖；
- **重复点赞规避**：写脚本通过 `PAIR_SLOT` 和确定性用户/视频组合避免重复点赞，因此本轮验证的是正常点赞成功路径，不覆盖重复点赞业务失败、取消点赞以及与异步落库竞态等边界场景。

---

## 9. 复现方式

完整压测可以直接执行统一脚本：

```bash
bash test/overall-stress-testing/scripts/run_all.sh
```

脚本会自动完成：恢复基线快照 → 灌入测试数据 → 生成 token → 清理测试 Redis 状态 → 启动日志/资源/队列采集 → 执行 smoke、热缓存读、冷缓存读、异步写、混合旅程各阶段 → 等待队列追平 → 保存最终快照并输出 `summary.tsv`。

常用参数覆盖示例：

```bash
# 提高写阶段速率，观察异步链路容量（注意 200 用户下的限流上限）
WRITE_RATE_STAGES="20 40 60" MIXED_RATE_STAGES="20 40 60" \
  bash test/overall-stress-testing/scripts/run_all.sh

# 仅做读阶段（跳过冷缓存或跳过数据库重置按需组合）
READ_VUS_STAGES="5 10 20 40" COLD_READ_VUS=20 \
  STAGE_DURATION=20s bash test/overall-stress-testing/scripts/run_all.sh
```

本轮原始结果位于：

```text
test/overall-stress-testing/results/run-20261228-222848/
├── summary.tsv               # 各阶段汇总
├── *.json / *.txt            # k6 原始指标与阶段输出
├── logs.log                  # backend-api / backend-worker 日志采样
├── docker-stats.log          # 容器 CPU / 内存 / IO 采样
├── rabbitmq-queues.log       # 队列深度轮询记录
├── rabbitmq-final.txt        # 压测结束队列状态
├── db-counts.txt             # 最终数据库计数
├── redis-stats.txt           # Redis INFO 快照
└── mysql-status.txt          # MySQL 连接与线程快照
```

压测章程与脚本说明见 `test/overall-stress-testing/README.md`。
