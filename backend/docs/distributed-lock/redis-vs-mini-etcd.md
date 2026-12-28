# Redis vs mini-etcd 分布式锁性能对比报告

> 数据来源：
> - `raw-data-redis.txt`
> - `raw-data-mini-etcd.txt`
>
> 测试代码：`backend/internal/infra/lock/lock_bench_test.go`、`etcd_bench_test.go`
>
> 结论先行：在相同测试口径下，mini-etcd 的 Lock/Unlock 延迟约为 Redis 的 **14~130 倍**，吞吐约为 Redis 的 **1/21~1/124**。功能与互斥语义上两者均表现正常（全部用例 `errors=0`），但当前 mini-etcd 实现（每次完整锁周期涉及 3 次 Raft 写 + bbolt 持久化）不适合高频、低延迟的锁场景；适合对强一致要求更高、QPS 相对较低的场景。

---

## 1. 测试环境与方法

### 1.1 环境

| 项目 | 配置 |
| --- | --- |
| CPU | AMD Ryzen 7 7840H with Radeon 780M Graphics |
| OS / Arch | linux / amd64（注意是 VMware 虚拟机，性能会偏低） |
| Redis | `redis:7-alpine`，Docker Compose 启动，端口 `6379`，开启 AOF（`--appendonly yes`），密码认证 |
| mini-etcd | 自研 mini-etcd，三节点 Docker Compose 集群，gRPC 端口 `10001/10002/10003`，mTLS |
| 网络 | 全部服务与压测进程运行在同一台宿主机，经 Docker 端口映射访问 |

> 说明：本机 Redis PING p50 约 `0.37ms`，相对原生 Linux 本机 Redis 偏高，主要来自 Docker 端口映射/AOF/机器负载等环境因素。报告重点看 Redis 与 mini-etcd 的**相对差距和扩展趋势**，绝对值会随运行环境影响。

### 1.2 压测模型

直接针对 `lock.Locker` 接口压测，不经过 Gin / MySQL / 业务序列化。

| Benchmark | 场景 | 说明 |
| --- | --- | --- |
| `*Locker_MultiKeyUncontended` | 多 key 无竞争 | 每个 worker 使用独立 key，每次 `Lock` 成功后立即 `Unlock`，反映正常业务分布下的锁层吞吐与延迟上限 |
| `*Locker_SingleKeyContended` | 单 key 高竞争 | 所有 worker 抢同一把锁，对应缓存击穿、同一上传会话并发等场景 |
| `RedisPing` | Redis RTT 基线 | 裸 `PING`，拆分 Redis 锁逻辑与网络 RTT 开销 |
| `EtcdGet` | mini-etcd 读基线 | 线性一致读 `Get`（Key 不存在），观测集群读路径延迟；不等同于 Redis PING |
| `RedisLocker_Disabled` | Redis 缓存禁用降级路径 | `Lock` 直接返回 `ok=false`，不访问 Redis；etcd 实现没有该降级路径，未设置对应用例 |

- 并发通过 `-cpu=1,4,8,16` 控制，benchmark 内 worker 数 = `runtime.GOMAXPROCS(0)`；
- 每个配置重复 `-count=3`，下列表格全部取 **3 次运行的中位数**；
- 指标：
  - `ns/op`：Go benchmark 输出的**分摊后**单次尝试平均耗时（高并发下会显著小于单次操作延迟）；
  - `lock-p50/p95/p99-ms`：每次 `Lock` 尝试耗时（含抢锁失败）；
  - `unlock-p50/p95/p99-ms`：成功获锁后 `Unlock` 耗时；
  - `attempts/s`：`Lock` 尝试吞吐（含失败尝试）；
  - `acquired-%`：抢锁成功率；
  - `errors`：Lock/Unlock/RPC 错误次数。

> 注：Redis 一轮有 4 个 benchmark，mini-etcd 一轮只有 3 个（多了 `EtcdGet`，没有 `Disabled`）。benchmark 进程总运行时间 `344.9s` vs `262.5s` 主要是用例数 `48 vs 36` 的差异，**不能用来比较性能**。

---

## 2. 多 key 无竞争（MultiKeyUncontended）

### 2.1 吞吐与 Lock 延迟

| 并发 | Redis ns/op（分摊） | mini-etcd ns/op（分摊） | Redis attempts/s | mini-etcd attempts/s | Redis lock p50 / p95 / p99 (ms) | mini-etcd lock p50 / p95 / p99 (ms) |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 0.793 ms | 16.52 ms | 1,261 | 60.5 | 0.3855 / 0.5545 / 0.6687 | 10.34 / 14.48 / 18.51 |
| 4 | 0.201 ms | 7.03 ms | 4,967 | 142.3 | 0.3676 / 0.7291 / 1.351 | 20.30 / 25.46 / 28.61 |
| 8 | 0.112 ms | 5.26 ms | 8,928 | 190.1 | 0.4147 / 0.8381 / 1.262 | 30.93 / 39.35 / 45.45 |
| 16 | 0.0756 ms | 4.20 ms | 13,220 | 238.0 | 0.5371 / 1.210 / 1.952 | 48.53 / 64.32 / 74.12 |

### 2.2 Unlock 延迟

| 并发 | Redis unlock p50 / p95 / p99 (ms) | mini-etcd unlock p50 / p95 / p99 (ms) |
| --- | --- | --- |
| 1 | 0.3927 / 0.5596 / 0.6641 | 5.349 / 8.229 / 9.781 |
| 4 | 0.3727 / 0.7409 / 1.274 | 7.283 / 10.30 / 11.53 |
| 8 | 0.4160 / 0.8412 / 1.291 | 10.33 / 15.01 / 17.79 |
| 16 | 0.5396 / 1.222 / 1.911 | 17.30 / 26.17 / 31.00 |

> 所有并发下两者 `acquired-%` 均为 100%，`errors=0`。

### 2.3 相对倍率（mini-etcd / Redis）

| 并发 | 吞吐差距（Redis/mini-etcd） | Lock p50 倍率 | Unlock p50 倍率 |
| --- | --- | --- | --- |
| 1 | 20.8× | 26.8× | 13.6× |
| 4 | 34.9× | 55.2× | 19.5× |
| 8 | 47.0× | 74.6× | 24.8× |
| 16 | 55.5× | 90.4× | 32.1× |

观察：

- Redis 从 1 → 16 并发吞吐提升约 **10.5×**，Lock p50 仅从 `0.386ms` 升至 `0.537ms`；
- mini-etcd 从 1 → 16 并发吞吐只提升约 **3.9×**，Lock p50 从 `10.34ms` 升至 `48.53ms`，呈明显排队特征；
- 两者延迟差距随并发增大而扩大，说明瓶颈不在锁本身的计算逻辑，而在 etcd 写路径的串行化。

---

## 3. 单 key 竞争（SingleKeyContended）

### 3.1 竞争结果与有效吞吐

| 并发 | Redis acquired-% | mini-etcd acquired-% | Redis attempts/s | mini-etcd attempts/s | Redis 有效抢锁/s | mini-etcd 有效抢锁/s |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 100% | 100% | 1,266 | 67.0 | 1,266.0 | 67.0 |
| 4 | 24.91% | 57.64% | 8,107 | 136.4 | 2,019.5 | 78.6 |
| 8 | 12.36% | 34.27% | 17,020 | 190.5 | 2,103.7 | 65.3 |
| 16 | 6.138% | 17.78% | 31,620 | 254.4 | 1,940.8 | 45.2 |

> 有效抢锁/s = `attempts/s × acquired-%`。

### 3.2 Lock / Unlock 延迟

| 并发 | 实现 | lock p50 / p95 / p99 (ms) | unlock p50 / p95 / p99 (ms) | ns/op（分摊） |
| --- | --- | --- | --- | --- |
| 1 | Redis | 0.3825 / 0.6185 / 0.9687 | 0.3919 / 0.6328 / 1.046 | 0.790 ms |
| 1 | mini-etcd | 9.585 / 11.73 / 12.96 | 5.018 / 6.480 / 7.479 | 14.93 ms |
| 4 | Redis | 0.3822 / 0.6267 / 0.7665 | 0.3904 / 0.6318 / 0.7736 | 0.123 ms |
| 4 | mini-etcd | 23.87 / 35.13 / 44.14 | 7.520 / 11.18 / 13.87 | 7.33 ms |
| 8 | Redis | 0.4060 / 0.6902 / 0.8684 | 0.4157 / 0.7009 / 0.8699 | 0.0588 ms |
| 8 | mini-etcd | 38.17 / 51.02 / 64.98 | 9.912 / 14.95 / 18.35 | 5.25 ms |
| 16 | Redis | 0.4511 / 0.8586 / 1.129 | 0.4618 / 0.8658 / 1.113 | 0.0316 ms |
| 16 | mini-etcd | 58.56 / 78.91 / 91.88 | 14.47 / 23.27 / 25.72 | 3.93 ms |

> 所有用例 `errors=0`。

观察：

- Redis 的 `acquired-%` 基本严格符合 `1/并发数`（`24.9% / 12.4% / 6.14%`），有效抢锁速率稳定在约 `1,900~2,100/s`，与单 key 串行持有周期吻合；
- mini-etcd 的 `acquired-%` 明显更高（`57.6% / 34.3% / 17.8%`），这**不是互斥失效**，而是由三阶段 RPC 模型导致的：
  - 每次尝试先花较长时间 `LeaseGrant`（尚未竞争 key），再进入 `Txn` 竞争点；
  - 成功者持锁到 `Unlock`（`LeaseRevoke`）完成，16 并发下这一阶段约 `14.5ms`；
  - 竞争失败的尝试 SDK 还会同步撤销孤儿租约。
  因此同一时刻并不是所有 worker 都挤在 `Txn` 上，成功率自然高于 `1/n`；
- 但 mini-etcd 的有效抢锁速率只有约 `45~79/s`，且随并发上升而下降——失败尝试也会产生 `LeaseGrant + Txn + LeaseRevoke` 三次 Raft 写，高竞争下大量写带宽被无效尝试消耗。

---

## 4. 基线路径与降级路径

### 4.1 Redis PING vs mini-etcd Get

| 并发 | Redis PING attempts/s | Redis ping p50 / p95 / p99 (ms) | mini-etcd Get attempts/s | EtcdGet p50 / p95 / p99 (ms) |
| --- | --- | --- | --- | --- |
| 1 | 2,656 | 0.3699 / 0.5243 / 0.6134 | 1,040 | 0.918 / 1.453 / 2.017 |
| 4 | 10,822 | 0.3533 / 0.6323 / 0.8929 | 3,395 | 1.059 / 2.179 / 3.232 |
| 8 | 20,337 | 0.3858 / 0.6569 / 0.8294 | 5,134 | 1.406 / 2.931 / 4.137 |
| 16 | 35,587 | 0.4257 / 0.8131 / 1.052 | 8,693 | 1.680 / 3.361 / 4.588 |

> 注意两者语义不同：Redis PING 是无状态内存操作；mini-etcd `Get` 是经过 ReadIndex 的线性一致读。该表只用于归因，不直接做减法对比。

解读：

- Redis 单并发 `Lock p50 = 0.3855ms`，相对 `PING p50 = 0.3699ms` 只多约 **15.6µs**（token 生成 + SETNX 调用）；`Unlock` 多约 **22.8µs**（Lua 校验删除）。Redis 锁延迟基本由网络 RTT 主导；
- mini-etcd 单并发 `Get p50 = 0.918ms`，而 `Lock p50 = 10.34ms`、`Unlock p50 = 5.349ms`，正好约为 2:1：
  - `Lock` = `LeaseGrant` + `Txn`，2 次 Raft 写；
  - `Unlock` = `LeaseRevoke`，1 次 Raft 写；
  - 一次完整 Lock+Unlock 周期 = **3 次 Raft 写**，每次约 5ms（共识复制 + bbolt 落盘）。

### 4.2 Redis Disabled（缓存禁用降级）

| 并发 | ns/op | attempts/s | acquired-% | lock p50 / p95 / p99 |
| --- | --- | --- | --- | --- |
| 1 | ~77 ns | ~13.0M | 0 | 20ns / 30ns / 40ns |
| 4 | ~20 ns | ~50.1M | 0 | 20ns / 30ns / 40ns |
| 8 | ~20 ns | ~50.5M | 0 | 20ns / 30ns / 40ns |
| 16 | ~20 ns | ~50.7M | 0 | 20ns / 30ns / 40ns |

符合预期：禁用时 `Lock` 只做内存标志判断并立即返回 `ok=false`，不产生网络访问。mini-etcd 实现没有该降级开关，无反应用例。

---

## 5. 结论与选型建议

### 5.1 结论

1. **正确性表现正常**：两套实现全部用例 `errors=0`；Redis 竞争成功率符合 `1/n`，mini-etcd 竞争成功率低于 100% 且有效抢锁率受串行化约束，没有观察到互斥失效迹象。
2. **性能差距显著**：无竞争场景下 mini-etcd 的 Lock p50 是 Redis 的 `27×`（单并发）到 `90×`（16 并发）；吞吐是 Redis 的 `1/21` 到 `1/56`。单 key 竞争 16 并发下 Lock p50 差距达到 `130×`。
3. **差距来源**：
   - Redis：单线程内存操作 + 一次 SETNX / 一次 Lua 脚本，本质是一次轻量 RPC；
   - mini-etcd：每次锁/解锁都要经过 Raft 多数派复制与 bbolt 持久化，完整周期 3 次写操作；并发时写请求在 Leader 上排队，延迟随并发线性增长，吞吐扩展性差。
4. **高竞争下 etcd 的失败尝试成本更高**：抢锁失败仍消耗 `LeaseGrant` + `Txn` + 撤销孤儿租约 `LeaseRevoke` 三次写，失败的尝试会反过来挤占有效写吞吐；Redis 失败只是一次极轻量的 SETNX。

### 5.2 选型建议

| 场景 | 建议 |
| --- | --- |
| 高频、低延迟的缓存击穿保护、接口幂等、短临界区 | 优先 Redis 锁：延迟低、吞吐高、失败尝试成本低 |
| 对锁正确性要求高，不能接受 Redis 故障切换/异步复制丢锁 | 考虑 etcd / mini-etcd，或使用带 fencing token 的强一致方案 |
| 低 QPS 的关键状态迁移、后台任务、上传会话级互斥 | mini-etcd 可接受（当前业务中的分片上传锁、通知业务键锁 QPS 不高，延迟增加约 10~60ms） |
| 高竞争同一 key | Redis 明显更合适；etcd 在高竞争下有效吞吐会进一步下降 |

### 5.3 项目中如何切换

项目通过配置 `LOCK_BACKEND=redis|etcd` 选择锁实现，无需改业务代码：

- Redis 实现：`internal/infra/lock/redis.go`（随机 token + SETNX + Lua 校验删除）
- mini-etcd 实现：`internal/infra/lock/etcd.go`（适配 `mini-etcd/pkg/client` 的 `Mutex`：租约 + Txn + 自动续租 + 撤销租约释放）
- 工厂：`internal/infra/lock/factory.go`

需要特别说明的语义差异：mini-etcd SDK 的 `Mutex` 会在持锁期间**后台自动续租**，因此进程存活但忘记 `Unlock` 时锁不会像 Redis 固定 TTL 那样自动过期；进程崩溃或 `Client.Close` 后仍会按 TTL 释放。用于业务时需接受这一差异。

---

## 6. 测试局限

- 单机 Docker 环境，Redis 基线 RTT 偏高（约 `0.37ms`），绝对数值不代表生产部署；同环境下对比相对结论有效；
- 仅做性能基准，未覆盖故障注入（节点宕机、网络分区、主从切换）下的锁可用性/正确性验证；本轮也未运行线性一致性检查器；
- Redis 与 mini-etcd 的 `Lock`/`Unlock` 语义并非完全等价：mini-etcd 有自动续租，Redis 为固定 TTL；
- `ns/op` 是分摊后的平均耗时，高并发下不能当作单次操作延迟看；
- 两组 benchmark 用例数不同（Redis 4 组 vs etcd 3 组），总耗时不可直接比较。

## 7. 复现命令

```bash
cd backend

# Redis
LOCK_BENCH_REDIS_ADDR=127.0.0.1:6379 \
LOCK_BENCH_REDIS_PASSWORD=123456 \
go test ./internal/infra/lock -run '^$' \
  -bench 'BenchmarkRedis' -benchtime=5s -count=3 -cpu=1,4,8,16

# mini-etcd（三节点 compose 已启动）
LOCK_BENCH_ETCD_CERT_DIR=/home/brianclark/learn/mini-etcd/certs \
go test ./internal/infra/lock -run '^$' \
  -bench 'BenchmarkEtcd' -benchtime=5s -count=3 -cpu=1,4,8,16
```
