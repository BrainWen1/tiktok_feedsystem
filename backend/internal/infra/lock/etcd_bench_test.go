package lock

// 锁层微基准（mini-etcd 实现）。
//
// 与 Redis 基准使用完全相同的 worker 模型、HDR 直方图与指标口径，
// 用于产出 Redis vs mini-etcd 的同口径对比数据。
//
// 运行示例（默认连接本机 docker compose 启动的三节点 mini-etcd）：
//
//	LOCK_BENCH_ETCD_ADDRS=127.0.0.1:10001,127.0.0.1:10002,127.0.0.1:10003 \
//	LOCK_BENCH_ETCD_CERT_DIR=../../../../../mini-etcd/certs \
//	go test ./internal/infra/lock -run '^$' \
//	  -bench 'BenchmarkEtcd' -benchtime=5s -count=3 -cpu=1,4,8,16
//
// 支持的环境变量：
//   - LOCK_BENCH_ETCD_ADDRS / ETCD_ADDRS：逗号分隔的 mini-etcd gRPC 地址，
//     默认 127.0.0.1:10001,127.0.0.1:10002,127.0.0.1:10003
//   - LOCK_BENCH_ETCD_CERT_DIR / ETCD_CERT_DIR：证书目录（内含 node1.crt/node1.key/ca.crt），
//     未设置时尝试本地 sibling 仓库 ../../../../../mini-etcd/certs
//   - LOCK_BENCH_ETCD_CERT_FILE / KEY_FILE / CA_FILE：单独指定证书文件路径时优先使用
//   - LOCK_BENCH_ETCD_CALL_TIMEOUT / ETCD_CALL_TIMEOUT：单次 RPC 默认超时，默认 3s
//
// 说明：
//   - mini-etcd 的 Lock 由 LeaseGrant + Txn 两次 Raft 写组成，Unlock 为 LeaseRevoke 一次写；
//     延迟会显著高于 Redis 的单条 SETNX/EVALSHA，这是共识写与内存单线程写的本质差异。
//   - BenchmarkEtcdGet 是线性一致读 Get 基线（经过 ReadIndex），用于拆分锁逻辑与集群 RTT/共识开销；
//     它不等同于 Redis PING，跨实现对比时只看数量级用于归因，不要直接相减下结论。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const etcdBenchProbeKey = "lockbench:etcd:probe"

func newBenchEtcdLocker(b *testing.B) *EtcdLocker {
	b.Helper()

	addrsRaw := benchEnv("LOCK_BENCH_ETCD_ADDRS", "ETCD_ADDRS", "127.0.0.1:10001,127.0.0.1:10002,127.0.0.1:10003")
	var addrs []string
	for _, part := range strings.Split(addrsRaw, ",") {
		if addr := strings.TrimSpace(part); addr != "" {
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		b.Fatalf("mini-etcd addresses are empty: set LOCK_BENCH_ETCD_ADDRS")
	}

	certFile := benchEnv("LOCK_BENCH_ETCD_CERT_FILE", "ETCD_CERT_FILE", "")
	keyFile := benchEnv("LOCK_BENCH_ETCD_KEY_FILE", "ETCD_KEY_FILE", "")
	caFile := benchEnv("LOCK_BENCH_ETCD_CA_FILE", "ETCD_CA_FILE", "")
	if certFile == "" || keyFile == "" || caFile == "" {
		certDir := benchEnv("LOCK_BENCH_ETCD_CERT_DIR", "ETCD_CERT_DIR", "")
		if certDir == "" {
			// go test 的工作目录是包目录（backend/internal/infra/lock）
			candidate := "../../../../../mini-etcd/certs"
			if _, err := os.Stat(filepath.Join(candidate, "node1.crt")); err == nil {
				certDir = candidate
			}
		}
		if certDir == "" {
			b.Fatalf("mini-etcd mTLS certs not found: set LOCK_BENCH_ETCD_CERT_FILE/KEY_FILE/CA_FILE or LOCK_BENCH_ETCD_CERT_DIR")
		}
		if certFile == "" {
			certFile = filepath.Join(certDir, "node1.crt")
		}
		if keyFile == "" {
			keyFile = filepath.Join(certDir, "node1.key")
		}
		if caFile == "" {
			caFile = filepath.Join(certDir, "ca.crt")
		}
	}

	callTimeout := 3 * time.Second
	if raw := benchEnv("LOCK_BENCH_ETCD_CALL_TIMEOUT", "ETCD_CALL_TIMEOUT", ""); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			b.Fatalf("invalid LOCK_BENCH_ETCD_CALL_TIMEOUT %q", raw)
		}
		callTimeout = d
	}

	locker, err := OpenEtcdLocker(EtcdConfig{
		Addrs:       addrs,
		CertFile:    certFile,
		KeyFile:     keyFile,
		CAFile:      caFile,
		CallTimeout: callTimeout,
	})
	if err != nil {
		b.Fatalf("create etcd locker: %v", err)
	}

	// mini-etcd 客户端惰性建连，这里用一次线性一致读确认集群可用（至少 2/3 节点存活）。
	probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := locker.client.Get(probeCtx, etcdBenchProbeKey); err != nil {
		_ = locker.Close()
		b.Fatalf("mini-etcd unavailable at %v: %v (是否已启动三节点 compose？)", addrs, err)
	}
	b.Cleanup(func() { _ = locker.Close() })
	return locker
}

// BenchmarkEtcdLocker_MultiKeyUncontended 每个 worker 独占一个 key，无竞争。
func BenchmarkEtcdLocker_MultiKeyUncontended(b *testing.B) {
	locker := newBenchEtcdLocker(b)

	prefix := fmt.Sprintf("lockbench:etcd:%d:%d:multi:", os.Getpid(), time.Now().UnixNano())
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	keys := make([]string, workers)
	for i := range keys {
		keys[i] = prefix + strconv.Itoa(i)
	}
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for _, key := range keys {
			_ = locker.client.Delete(ctx, key)
		}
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

// BenchmarkEtcdLocker_SingleKeyContended 所有 worker 抢同一把锁。
func BenchmarkEtcdLocker_SingleKeyContended(b *testing.B) {
	locker := newBenchEtcdLocker(b)

	key := fmt.Sprintf("lockbench:etcd:%d:%d:single", os.Getpid(), time.Now().UnixNano())
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = locker.client.Delete(ctx, key)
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

// BenchmarkEtcdGet 线性一致读 Get 基线（key 不存在），用于观测集群共识读延迟。
func BenchmarkEtcdGet(b *testing.B) {
	locker := newBenchEtcdLocker(b)

	key := fmt.Sprintf("lockbench:etcd:%d:%d:missing", os.Getpid(), time.Now().UnixNano())
	summary := runBenchWorkers(b, func(ctx context.Context, _, _ int) benchSample {
		start := time.Now()
		_, err := locker.client.Get(ctx, key)
		return benchSample{firstDur: time.Since(start), err: err}
	})
	reportSummary(b, "get", summary)
}
