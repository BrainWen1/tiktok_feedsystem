# Redis vs mini-etcd 分布式锁端到端 HTTP 压测报告

> 数据来源：
> - `raw-data-redis-norace.txt`
> - `raw-data-redis-race.txt`
> - `raw-data-mini-etcd-norace.txt`
> - `raw-data-mini-etcd-race.txt`
>
> 压测脚本：`test/stress/lock_e2e.js`
>
> 结论先行：在 16 VU、30s 的端到端场景下，全部用例 `checks=100%`、`unexpected_errors=0`，两套锁实现功能正常。无竞争场景下 mini-etcd 吞吐约为 Redis 的 `1/4.9`，端到端平均延迟约为 Redis 的 `4.9 倍`；单 key 高竞争场景下 mini-etcd 吞吐约为 Redis 的 `1/6.0`，平均延迟约为 `6.0 倍`，且 p95/p99 尾部延迟明显更高（p95 `1.24s`、p99 `1.92s`）。

---

## 1. 测试环境与方法

### 1.1 环境

| 项目 | 配置 |
| --- | --- |
| CPU | AMD Ryzen 7 7840H with Radeon 780M Graphics |
| OS / Arch | linux / amd64（VMware 虚拟机环境，绝对性能偏低） |
| 部署 | Docker Compose，同机部署 mysql、redis、rabbitmq、backend-api、backend-worker、nginx |
| Redis | `redis:7-alpine`，开启 AOF，密码认证 |
| mini-etcd | 自研 mini-etcd 三节点 Docker Compose 集群，gRPC 端口 `10001/10002/10003`，mTLS |
| 访问入口 | `http://localhost/api`，经 Nginx 反代到 `backend-api:8080` |
| 压测工具 | k6 v2.4.0 |

锁后端通过根目录 `.env.docker` 中的 `LOCK_BACKEND` 切换：

- Redis 场景：`LOCK_BACKEND=redis`
- mini-etcd 场景：`LOCK_BACKEND=etcd`，并配合 `docker-compose.yml + docker-compose.etcd.yml` 挂载证书、加入 `mini-etcd_minietcd-net` 网络

### 1.2 压测接口与链路

所有请求均打到分片上传接口：

```text
POST /video/chunk/upload?upload_id=<id>&index=0
Authorization: Bearer <token>
Content-Type: application/octet-stream
body: 1 字节
```

上传会话 `file_size=1`，只有分片 0，期望大小为 1 字节。`ChunkService.SaveChunk` 的完整处理过程持锁：

1. `locker.Lock(ctx, "chunk:lock:<upload_id>", 30s)` 获取分布式锁；
2. 读取上传会话；
3. 分片写入临时文件、`fsync`、原子 rename；
4. 更新并回写 Redis 会话；
5. `defer` 释放锁。

因此一次请求覆盖完整链路：

```text
k6 -> Nginx -> Gin/Auth 中间件 -> 分布式锁 Lock
    -> 会话读取 -> 本地分片落盘(fsync/rename) -> 会话回写 Redis -> Unlock
```

需要注意：这是**端到端 HTTP 压测**，不是锁层微基准。请求耗时同时包含 Nginx 代理、JWT 鉴权（访问 Redis 校验 token epoch/黑名单）、分片落盘、会话读写等公共开销；锁后端的差异会与这些公共开销叠加。

### 1.3 压测配置

| 场景 | `TEST_MODE` | VU | 时长 | 说明 |
| --- | --- | --- | --- | --- |
| 多 key 无竞争 | `multi` | 16 | 30s | 每个 VU 使用独立 `upload_id`，锁 key 互不冲突 |
| 单 key 高竞争 | `single` | 16 | 30s | 所有 VU 共用同一个 `upload_id`，竞争同一把锁 |

- 每个 VU 循环执行上传请求，无额外 sleep；
- `upload_ok`：上传成功次数；
- `lock_busy`：抢锁等待超过 3s 返回“上传会话处理中”的次数（本期所有用例均为 0）；
- `upload_duration`：单次上传请求端到端耗时，报告中的延迟均取该指标；
- 每个组合只运行 1 次 30s（未做多次重复取中位数）；
- k6 的 `http_reqs` 包含 setup/teardown 请求（登录、创建/取消会话），略大于实际压测迭代数；如 `norace` 场景多 34 次（16 次创建会话 + 16 次取消会话 + 健康检查/登录），`race` 场景多 4 次。

---

## 2. 多 key 无竞争场景（`TEST_MODE=multi`）

### 2.1 结果汇总

| 后端 | iterations | 吞吐 (req/s) | avg | med (p50) | p95 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Redis | 22,222 | 734.9 | 21.30 ms | 18.90 ms | 40.71 ms | 56.55 ms | 159.11 ms |
| mini-etcd | 4,604 | 151.0 | 103.83 ms | 102.13 ms | 139.87 ms | 158.74 ms | 225.42 ms |

- 全部迭代成功：Redis 22,222/22,222，mini-etcd 4,604/4,604；
- `checks` 100%，`unexpected_errors=0%`，`http_req_failed=0%`，`lock_busy=0`；
- `upload_duration` 为 k6 自定义指标，统计口径仅包含 `default` 压测函数内的上传请求；`http_req_duration` 与其均值基本一致（差值来自 setup/teardown 的少量请求）。

### 2.2 相对差距

| 指标 | Redis | mini-etcd | 倍率（mini-etcd / Redis） |
| --- | --- | --- | --- |
| 吞吐 | 734.9 req/s | 151.0 req/s | 吞吐为 Redis 的 `1/4.87` |
| avg | 21.30 ms | 103.83 ms | `4.87×` |
| p50 | 18.90 ms | 102.13 ms | `5.40×` |
| p95 | 40.71 ms | 139.87 ms | `3.44×` |
| p99 | 56.55 ms | 158.74 ms | `2.81×` |

### 2.3 结果解读

1. **吞吐与平均耗时互相吻合**：16 个 VU 下 `16 / 吞吐 ≈ avg`：
   - Redis：`16 / 734.9 ≈ 21.8ms`，avg 为 `21.30ms`；
   - mini-etcd：`16 / 151.0 ≈ 106.0ms`，avg 为 `103.83ms`。
2. **公共链路开销占比不可忽视**：无竞争时 Redis 端到端 p50 为 `18.9ms`，明显高于单次纯 Redis 锁的亚毫秒级开销，主要来自 16 并发下的分片 `fsync` 落盘、鉴权与会话 Redis 读写、虚拟机磁盘竞争等。锁层微基准中 Redis 与 mini-etcd 的 16 并发无竞争吞吐差为 55.5 倍，而端到端只有约 4.9 倍，原因是公共链路把两者的差距稀释了。
3. **mini-etcd 延迟主要来自锁路径**：mini-etcd 端到端 p50 约 `102ms`，在公共链路之外叠加了并发下多次 Raft 写的锁获取/释放开销（锁层微基准中 16 并发下 Lock p50≈48.5ms、Unlock p50≈17.3ms），数量级一致。
4. **Redis 尾部更长并非锁导致**：Redis p95/p99 仍达到 `40.7ms / 56.6ms`，更多来自 16 并发下虚拟机磁盘 fsync 排队；mini-etcd 因锁本身耗时更长，把部分并发摊平，所以 p95/p99 相对倍率（3.4× / 2.8×）小于 p50 倍率（5.4×）。

---

## 3. 单 key 高竞争场景（`TEST_MODE=single`）

### 3.1 结果汇总

| 后端 | iterations | 吞吐 (req/s) | avg | med (p50) | p95 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Redis | 7,991 | 263.9 | 59.93 ms | 4.87 ms | 258.97 ms | 462.97 ms | 1.27 s |
| mini-etcd | 1,331 | 43.7 | 362.11 ms | 191.61 ms | 1.24 s | 1.92 s | 2.78 s |

- 全部迭代成功：Redis 7,991/7,991，mini-etcd 1,331/1,331；
- `checks` 100%，`unexpected_errors=0%`，`http_req_failed=0%`；
- `lock_busy=0`：`upload_ok` 次数等于全部迭代数，没有请求因等待超 3s 返回“上传会话处理中”；
- mini-etcd 最大单请求耗时 `2.78s`，已接近 `ChunkService.acquireLock` 的 3s 等待上限，但尚未触发失败。

### 3.2 相对差距

| 指标 | Redis | mini-etcd | 倍率（mini-etcd / Redis） |
| --- | --- | --- | --- |
| 吞吐 | 263.9 req/s | 43.7 req/s | 吞吐为 Redis 的 `1/6.04` |
| avg | 59.93 ms | 362.11 ms | `6.04×` |
| p50 | 4.87 ms | 191.61 ms | `39.3×` |
| p95 | 258.97 ms | 1.24 s | `4.79×` |
| p99 | 462.97 ms | 1.92 s | `4.15×` |

### 3.3 结果解读

1. **Redis 的“低 p50 + 高 avg”是 50ms 轮询重试造成的**：
   - 竞争失败的请求不会立即返回，而是进入 `acquireLock` 的 `50ms` 轮询重试；
   - Redis 抢锁本身很快（亚毫秒级），所以第一轮就拿到锁的请求耗时接近正常处理时间，p50 仅 `4.87ms`；
   - 没抢到的请求按 50ms 台阶等待，p95 `259ms ≈ 5×50ms`、p99 `463ms ≈ 9×50ms`，呈典型重试阶梯尾部，拉高整体 avg 至 `59.93ms`。
2. **mini-etcd 吞吐已被 etcd 串行锁周期限制住**：
   - 16 并发下有效吞吐 `43.7/s`；
   - 这与锁层微基准单 key 16 并发下的有效抢锁率 `45.2/s` 几乎一致，说明瓶颈不再是 HTTP/磁盘公共链路，而是 etcd 每次完整锁周期的 3 次 Raft 写（Lock = `LeaseGrant + Txn`，Unlock = `LeaseRevoke`）在 Leader 上串行排队；
   - 抢锁失败的尝试同样消耗租约创建/Txn/孤儿租约撤销等写操作，高竞争下进一步挤占有效写吞吐，因此 p95/p99 恶化到 `1.24s / 1.92s`。
3. **与锁层微基准的倍率差异**：
   - 锁层单 key 16 并发下 Redis 有效抢锁率约 `1,941/s`，mini-etcd 约 `45.2/s`，差距约 43 倍；
   - 端到端吞吐差距缩小到约 6 倍，是因为这里每次成功请求在持锁期间还要完成会话读取、1 字节分片 `fsync` 写入与会话回写，持锁时间显著长于微基准里的纯 Lock/Unlock，同时 Redis 侧还被 50ms 轮询间隔限制；
   - 但两者都指向同一结论：单 key 竞争下 mini-etcd 的串行化代价远高于 Redis。

---

## 4. 综合结论

1. **正确性/稳定性正常**：四组用例全部无错误、无失败阈值；吞吐与平均耗时满足 Little's Law 形态（`16 / 吞吐 ≈ avg`）；高竞争下也没有出现互斥失效或锁等待超时失败。
2. **no-race 场景**：mini-etcd 端到端吞吐约为 Redis 的 `1/4.9`，平均延迟约为 `4.9 倍`，p50 约为 `5.4 倍`；差距小于纯锁层微基准，因为端到端里包含大量公共开销（Nginx、鉴权、Redis 会话、磁盘 fsync）。
3. **single-key 竞争场景**：mini-etcd 吞吐约为 Redis 的 `1/6.0`，平均延迟约为 `6.0 倍`，p50 `39 倍`，p95/p99 达到 `1.24s / 1.92s`，最大耗时接近 3s 抢锁等待上限；Redis 则表现为低 p50、长重试尾部。
4. **选型建议**：
   - 分片上传这类高频、有并发竞争风险的短临界区场景，优先使用 Redis 锁；
   - mini-etcd 锁若用于当前业务，低并发无竞争下每次上传会额外增加约 `80ms` 级延迟（p50 从 ~19ms 升至 ~102ms），高竞争单 key 下可能放大到秒级，只适合 QPS 很低、对强一致要求高于延迟要求的场景。

---

## 5. 测试局限

- 单机 Docker + VMware 虚拟机环境，磁盘 fsync 和网络 RTT 高于物理机，绝对值不代表生产部署，但同环境下 Redis/mini-etcd 的相对趋势有效；
- 每个组合仅 1 次 30s 采样，未做多轮重复取中位数；Redis no-race 在 30s 内从前期约 800+ req/s 回落到后期约 600+ req/s，存在虚拟机负载波动；
- 只测了 `VUS=16`，未测 `VUS=1/4/8` 扩展曲线；
- 端到端请求包含 Nginx、JWT 鉴权、分片落盘、会话 Redis 读写，不能当作纯锁性能与锁层微基准直接等价比较；
- 压测接口为 1 字节分片，但每次仍执行完整 fsync/rename 与会话更新，真实大分片上传的 I/O 占比会更高，锁后端差距可能被进一步稀释；
- 所有请求使用同一测试账号，登录/注册仅用于 setup；压测主体为已鉴权的上传请求；
- mini-etcd SDK 的 `Mutex` 持锁期间会自动后台续租，与 Redis 固定 TTL 语义不同，本报告只比较性能与 HTTP 可用性，不覆盖故障注入/租约异常场景。

---

## 6. 复现命令

```bash
# 1. 构建后端镜像（dockerfile 通过 additional_contexts 注入 ../mini-etcd）
docker compose build backend-api backend-worker

# 2. Redis 后端
# 编辑 .env.docker: LOCK_BACKEND=redis
docker compose up -d
docker compose restart nginx
docker compose logs --tail=50 backend-api | grep "locker initialized"  # backend=redis

k6 run -e TEST_MODE=multi  -e VUS=16 -e DURATION=30s test/stress/lock_e2e.js
k6 run -e TEST_MODE=single -e VUS=16 -e DURATION=30s test/stress/lock_e2e.js

# 3. mini-etcd 后端
# 编辑 .env.docker: LOCK_BACKEND=etcd
docker compose -f docker-compose.yml -f docker-compose.etcd.yml up -d
docker compose -f docker-compose.yml -f docker-compose.etcd.yml restart nginx
docker compose logs --tail=50 backend-api | grep "locker initialized"  # backend=etcd

k6 run -e TEST_MODE=multi  -e VUS=16 -e DURATION=30s test/stress/lock_e2e.js
k6 run -e TEST_MODE=single -e VUS=16 -e DURATION=30s test/stress/lock_e2e.js
```

脚本参数与结果指标说明见 `test/stress/README.md`；锁层微基准对比见 `backend/docs/distributed-lock/redis-vs-mini-etcd.md`。
