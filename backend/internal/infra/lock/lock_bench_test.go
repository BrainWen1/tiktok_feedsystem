package lock

// 锁层微基准（Redis 实现）。
//
// 直接针对 lock.Locker 接口压测 Lock/Unlock，不经过 Gin / MySQL / 缓存序列化，
// 用于产出锁实现本身的吞吐与延迟分位数报告；后续接入 etcd 实现后，
// 使用同一组 benchmark 即可同口径对比。
//
// 运行示例（默认连接本机 docker compose 的 Redis）：
//
//	LOCK_BENCH_REDIS_ADDR=127.0.0.1:6379 \
//	LOCK_BENCH_REDIS_PASSWORD=123456 \
//	go test ./internal/infra/lock -run '^$' \
//	  -bench 'BenchmarkRedis' -benchtime=5s -count=3 -cpu=1,4,8,16
//
// 支持的环境变量：
//   - LOCK_BENCH_REDIS_ADDR / REDIS_ADDR：Redis 地址，默认 127.0.0.1:6379
//   - LOCK_BENCH_REDIS_PASSWORD / REDIS_PASSWORD：Redis 密码，默认 123456
//   - LOCK_BENCH_REDIS_DB：Redis DB，默认 0
//
// 输出指标：
//   - ns/op：每次 Lock 尝试的平均耗时（含抢锁失败）
//   - lock-p50/p95/p99-ms：每次 Lock 尝试的耗时分位数
//   - unlock-p50/p95/p99-ms：解锁耗时（仅统计成功抢到锁后的 Unlock）
//   - acquired-%：抢锁成功率（高竞争场景会明显下降）
//   - attempts/s：Lock 尝试吞吐
//   - errors：Lock/Unlock/Redis 错误次数
//
// 场景：
//   - BenchmarkRedisLocker_MultiKeyUncontended：每个 goroutine 使用独立 key，
//     对应真实业务中不同视频/不同上传会话各自持锁，测锁层吞吐上限；
//   - BenchmarkRedisLocker_SingleKeyContended：所有 goroutine 抢同一把锁，
//     对应视频缓存击穿或同一上传会话并发分片，测竞争下的延迟与成功率；
//   - BenchmarkRedisLocker_Disabled：Redis 缓存禁用时的降级路径；
//   - BenchmarkRedisPing：裸 Redis PING RTT 基线，用来把网络 RTT 与锁开销拆开。
//
// 并发度通过 -cpu 控制（基准内 worker 数 = runtime.GOMAXPROCS(0)）。
// 注意：测延迟分布时不要加 -race，race 检测会显著放大耗时。

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"feedsystem/internal/infra/cache"

	hdrhistogram "github.com/HdrHistogram/hdrhistogram-go"
)

const (
	benchLockTTL   = 5 * time.Second
	benchMaxTrack  = 10 * time.Second
	benchHistDigit = 3
)

// benchSample 是一次操作的采样结果。
// firstDur 记录 Lock / Ping 耗时，secondDur 记录 Unlock 耗时（hasSecond 为 true 时有效）。
type benchSample struct {
	firstDur  time.Duration
	secondDur time.Duration
	hasSecond bool
	acquired  bool
	err       error
}

type benchSummary struct {
	lockHist   *hdrhistogram.Histogram
	unlockHist *hdrhistogram.Histogram
	attempts   int64
	acquired   int64
	errs       int64
	elapsed    time.Duration
}

// newBenchRedisCache 连接真实 Redis（不能用 miniredis：需要真实网络与服务端单线程行为）。
func newBenchRedisCache(b *testing.B) *cache.RedisCache {
	b.Helper()

	addr := benchEnv("LOCK_BENCH_REDIS_ADDR", "REDIS_ADDR", "127.0.0.1:6379")
	password := benchEnv("LOCK_BENCH_REDIS_PASSWORD", "REDIS_PASSWORD", "123456")
	db := 0
	if raw := benchEnv("LOCK_BENCH_REDIS_DB", "", ""); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			b.Fatalf("invalid LOCK_BENCH_REDIS_DB %q: %v", raw, err)
		}
		db = v
	}

	c := cache.NewRedisCache(addr, password, db)
	pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Ping(pingCtx); err != nil {
		_ = c.Close()
		b.Fatalf("redis unavailable at %s: %v (是否已 docker compose up？可用 LOCK_BENCH_REDIS_ADDR/PASSWORD 覆盖)", addr, err)
	}
	b.Cleanup(func() { _ = c.Close() })
	return c
}

func benchEnv(primary, fallback, def string) string {
	for _, key := range []string{primary, fallback} {
		if key == "" {
			continue
		}
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
	}
	return def
}

func newBenchHist() *hdrhistogram.Histogram {
	return hdrhistogram.New(1, int64(benchMaxTrack), benchHistDigit)
}

func recordDuration(h *hdrhistogram.Histogram, d time.Duration) {
	v := d.Nanoseconds()
	if v < 1 {
		v = 1
	}
	if max := int64(benchMaxTrack); v > max {
		v = max
	}
	_ = h.RecordValue(v)
}

// runBenchWorkers 按 b.N 拆分给 GOMAXPROCS 个 worker 并发执行，并汇总延迟分布。
// worker 数也受 b.N 限制（校准轮 b.N=1 时只启动 1 个 worker）。
func runBenchWorkers(b *testing.B, op func(ctx context.Context, worker, iter int) benchSample) benchSummary {
	b.Helper()

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	total := b.N
	if workers > total {
		workers = total
	}
	if workers < 1 {
		workers = 1
	}

	perWorker := total / workers
	remainder := total % workers

	lockHists := make([]*hdrhistogram.Histogram, workers)
	unlockHists := make([]*hdrhistogram.Histogram, workers)
	acquired := make([]int64, workers)
	errs := make([]int64, workers)

	for i := 0; i < workers; i++ {
		lockHists[i] = newBenchHist()
		unlockHists[i] = newBenchHist()
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	b.ResetTimer()
	start := time.Now()
	for w := 0; w < workers; w++ {
		n := perWorker
		if w < remainder {
			n++
		}
		wg.Add(1)
		go func(worker, ops int) {
			defer wg.Done()
			for i := 0; i < ops; i++ {
				s := op(ctx, worker, i)
				recordDuration(lockHists[worker], s.firstDur)
				if s.hasSecond {
					recordDuration(unlockHists[worker], s.secondDur)
				}
				if s.acquired {
					acquired[worker]++
				}
				if s.err != nil {
					errs[worker]++
				}
			}
		}(w, n)
	}
	wg.Wait()
	elapsed := time.Since(start)
	b.StopTimer()

	summary := benchSummary{
		lockHist:   newBenchHist(),
		unlockHist: newBenchHist(),
		attempts:   int64(total),
		elapsed:    elapsed,
	}
	for i := 0; i < workers; i++ {
		summary.lockHist.Merge(lockHists[i])
		summary.unlockHist.Merge(unlockHists[i])
		summary.acquired += acquired[i]
		summary.errs += errs[i]
	}
	return summary
}

func reportSummary(b *testing.B, prefix string, s benchSummary) {
	b.Helper()

	reportLatency := func(name string, h *hdrhistogram.Histogram) {
		if h == nil || h.TotalCount() == 0 {
			return
		}
		toMs := func(ns int64) float64 { return float64(ns) / float64(time.Millisecond) }
		b.ReportMetric(toMs(h.ValueAtQuantile(50)), name+"-p50-ms")
		b.ReportMetric(toMs(h.ValueAtQuantile(95)), name+"-p95-ms")
		b.ReportMetric(toMs(h.ValueAtQuantile(99)), name+"-p99-ms")
	}
	reportLatency(prefix, s.lockHist)
	reportLatency("unlock", s.unlockHist)

	if prefix == "lock" && s.attempts > 0 {
		b.ReportMetric(float64(s.acquired)/float64(s.attempts)*100, "acquired-%")
	}
	if s.elapsed > 0 {
		b.ReportMetric(float64(s.attempts)/s.elapsed.Seconds(), "attempts/s")
	}
	b.ReportMetric(float64(s.errs), "errors")
}

// BenchmarkRedisLocker_MultiKeyUncontended 每个 worker 独占一个 key，
// 无锁竞争，衡量锁层在正常业务分布下的吞吐与延迟上限。
func BenchmarkRedisLocker_MultiKeyUncontended(b *testing.B) {
	redisCache := newBenchRedisCache(b)
	locker := NewRedisLocker(redisCache)

	prefix := fmt.Sprintf("lockbench:%d:%d:multi:", os.Getpid(), time.Now().UnixNano())
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	keys := make([]string, workers)
	for i := range keys {
		keys[i] = prefix + strconv.Itoa(i)
	}
	b.Cleanup(func() {
		_ = redisCache.Client().Del(context.Background(), keys...).Err()
	})

	summary := runBenchWorkers(b, func(ctx context.Context, worker, _ int) benchSample {
		key := keys[worker%len(keys)]
		start := time.Now()
		token, ok, err := locker.Lock(ctx, key, benchLockTTL)
		lockDur := time.Since(start)
		if err != nil {
			return benchSample{firstDur: lockDur, err: err}
		}
		if !ok {
			return benchSample{firstDur: lockDur}
		}
		unlockStart := time.Now()
		unlockErr := locker.Unlock(ctx, key, token)
		return benchSample{
			firstDur:  lockDur,
			secondDur: time.Since(unlockStart),
			hasSecond: true,
			acquired:  true,
			err:       unlockErr,
		}
	})
	reportSummary(b, "lock", summary)
}

// BenchmarkRedisLocker_SingleKeyContended 所有 worker 抢同一把锁，
// 对应缓存击穿 / 同一上传会话并发分片，衡量高竞争下的延迟与抢锁成功率。
func BenchmarkRedisLocker_SingleKeyContended(b *testing.B) {
	redisCache := newBenchRedisCache(b)
	locker := NewRedisLocker(redisCache)

	key := fmt.Sprintf("lockbench:%d:%d:single", os.Getpid(), time.Now().UnixNano())
	b.Cleanup(func() {
		_ = redisCache.Client().Del(context.Background(), key).Err()
	})

	summary := runBenchWorkers(b, func(ctx context.Context, _, _ int) benchSample {
		start := time.Now()
		token, ok, err := locker.Lock(ctx, key, benchLockTTL)
		lockDur := time.Since(start)
		if err != nil {
			return benchSample{firstDur: lockDur, err: err}
		}
		if !ok {
			return benchSample{firstDur: lockDur}
		}
		unlockStart := time.Now()
		unlockErr := locker.Unlock(ctx, key, token)
		return benchSample{
			firstDur:  lockDur,
			secondDur: time.Since(unlockStart),
			hasSecond: true,
			acquired:  true,
			err:       unlockErr,
		}
	})
	reportSummary(b, "lock", summary)
}

// BenchmarkRedisLocker_Disabled 缓存禁用时的降级路径：
// Lock 应立即返回 ok=false 且不访问 Redis。
func BenchmarkRedisLocker_Disabled(b *testing.B) {
	redisCache := newBenchRedisCache(b)
	redisCache.Disable()
	locker := NewRedisLocker(redisCache)

	key := fmt.Sprintf("lockbench:%d:%d:disabled", os.Getpid(), time.Now().UnixNano())
	summary := runBenchWorkers(b, func(ctx context.Context, _, _ int) benchSample {
		start := time.Now()
		_, ok, err := locker.Lock(ctx, key, benchLockTTL)
		return benchSample{firstDur: time.Since(start), acquired: ok, err: err}
	})
	reportSummary(b, "lock", summary)
}

// BenchmarkRedisPing 裸 Redis PING 基线，用来判断锁延迟主要来自网络 RTT 还是锁逻辑。
func BenchmarkRedisPing(b *testing.B) {
	redisCache := newBenchRedisCache(b)

	summary := runBenchWorkers(b, func(ctx context.Context, _, _ int) benchSample {
		start := time.Now()
		err := redisCache.Ping(ctx)
		return benchSample{firstDur: time.Since(start), err: err}
	})
	reportSummary(b, "ping", summary)
}
