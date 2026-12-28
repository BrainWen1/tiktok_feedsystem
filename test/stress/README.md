# 端到端 HTTP 分布式锁压测（k6）

`lock_e2e.js` 通过真实 HTTP 接口压测分布式锁链路，用于对比 `LOCK_BACKEND=redis` 与 `LOCK_BACKEND=etcd`。

## 压测接口

所有请求都打到分片上传：

```text
POST /video/chunk/upload?upload_id=<id>&index=0
```

请求体为 1 字节二进制（会话 `file_size=1`，仅 1 个分片）。`ChunkService.SaveChunk` 在读取/写盘/回写会话前后会获取并释放 `upload_id` 维度的分布式锁，因此一次请求完整覆盖：

`k6 -> Nginx -> Gin -> 分布式锁 Lock/Unlock -> Redis 会话 -> 本地分片落盘`

两种模式：

| 模式 | 锁 key 分布 | 用途 |
| --- | --- | --- |
| `TEST_MODE=multi` | 每个 VU 独立 `upload_id` | 多 key 无竞争，观察锁层极限吞吐与延迟 |
| `TEST_MODE=single` | 所有 VU 共用同一 `upload_id` | 单 key 高竞争，观察排队与抢锁失败（`lock_busy`） |

## 运行方式

### 1. 构建并启动后端

后端容器读取的是根目录 `.env.docker`（compose 的 `env_file`），不是 `backend/configs/.env.dev`。`.env.dev` 只在镜像构建时被拷进镜像，修改后需要重新构建才会生效；本地对比统一改 `.env.docker`，切锁后端只需重建容器。

首次或代码变更后先构建（`dockerfile` 会通过 `additional_contexts` 注入同级仓库 `../mini-etcd` 作为 `replace mini-etcd => ../../mini-etcd` 的源码）：

```bash
docker compose build backend-api backend-worker
```

Redis 锁：

```bash
# .env.docker 中 LOCK_BACKEND=redis
docker compose up -d
docker compose restart nginx   # 后端容器重建后刷新 nginx 的 DNS 缓存
docker compose logs --tail=50 backend-api | grep "locker initialized"
# 期望：{"backend": "redis"}
```

mini-etcd 锁（需先启动 mini-etcd 三节点集群，且 `../mini-etcd/certs` 存在）：

```bash
# 把 .env.docker 中 LOCK_BACKEND 改为 etcd
docker compose -f docker-compose.yml -f docker-compose.etcd.yml up -d
docker compose -f docker-compose.yml -f docker-compose.etcd.yml restart nginx
docker compose logs --tail=50 backend-api | grep "locker initialized"
# 期望：{"backend": "etcd"}
```

`docker-compose.etcd.yml` 负责挂载证书并让后端容器加入 `mini-etcd_minietcd-net` 网络；如果 mini-etcd 的 compose 项目名/网络名不同，可用环境变量 `MINI_ETCD_NETWORK` 覆盖。

### 2. 运行 k6

默认目标 `http://localhost/api`（经 Nginx），压测前脚本会检查 `/healthz`、自动登录（默认用户 `k6_stress_user` / `K6Pass12345`，首次自动注册），并在 teardown 里取消上传会话。

```bash
# 无竞争场景
k6 run -e TEST_MODE=multi  -e VUS=16 -e DURATION=30s \
  --summary-export=test/stress/redis-multi-v16.json \
  test/stress/lock_e2e.js
```
```bash
# 单 key 竞争场景
k6 run -e TEST_MODE=single -e VUS=16 -e DURATION=30s \
  --summary-export=test/stress/redis-single-v16.json \
  test/stress/lock_e2e.js
```

切换后端后重复同样命令即可（也可以先跑 `VUS=1/4/8/16` 观察扩展趋势）。

常用环境变量：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `BASE_URL` | `http://localhost/api` | 经 Nginx 访问；直连后端可设为 `http://127.0.0.1:8080` |
| `TEST_MODE` | `multi` | `multi` 或 `single` |
| `VUS` | `8` | 并发 VU 数 |
| `DURATION` | `30s` | 压测时长 |
| `SLEEP_SECONDS` | `0` | 每次迭代后休眠秒数 |
| `K6_USERNAME` / `K6_PASSWORD` | `k6_stress_user` / `K6Pass12345` | 压测账号 |
| `K6_TOKEN` | 空 | 直接指定 access token，跳过登录/注册（避开登录限流时使用） |

## 结果怎么看

- 自定义指标 `upload_duration`：每次上传请求的端到端耗时（含 Nginx、鉴权、锁等待、业务处理、落盘）；关注 `med`（p50）/ `p(95)` / `p(99)`；
- `upload_ok`：成功拿到锁并完成上传的次数；
- `lock_busy`：抢锁等待超过 3s 返回“上传会话处理中”的次数（`single` 高并发下可能出现，属于预期业务响应）；
- `unexpected_errors`：非成功且非 `lock_busy` 的响应（如 401/429/5xx/网络错误），阈值要求为 0。

> 登录接口按 IP 限制 10 次/分钟，注册 5 次/分钟；短时间反复重跑时如果触发 429，可等待窗口过期或通过 `K6_TOKEN` 直接传入已有 token。
