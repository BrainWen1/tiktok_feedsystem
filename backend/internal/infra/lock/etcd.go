package lock

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	etcdclient "mini-etcd/pkg/client"
)

// EtcdLocker 是 lock.Locker 对 mini-etcd SDK Mutex 的适配层。
//
// 锁的租约、Txn 抢锁、后台续租、Unlock 撤销租约以及 Client.Close 时释放仍持有的锁，
// 全部复用 mini-etcd/pkg/client 的 *client.Mutex 实现，这里只负责把 Locker 接口的
// 无状态 token 语义映射到 SDK 有状态的 *client.Mutex 实例：
//   - Lock 成功时分配随机 token，并记录 token -> {key, mutex}；
//   - Unlock 时按 token 找回 Mutex 调用 Unlock，再删除映射；
//   - 注意 SDK Mutex 会在持锁期间自动续租，语义与 Redis 的固定 TTL 到期不同：
//     进程崩溃/Client.Close 后租约会在 TTL 内过期释放，但进程存活且一直不 Unlock 时锁不会过期。
type EtcdLocker struct {
	client *etcdclient.Client
	held   sync.Map // token(string) -> heldEtcdLock
}

type heldEtcdLock struct {
	key string
	mu  *etcdclient.Mutex
}

// NewEtcdLocker 使用已构造好的 mini-etcd SDK Client 创建锁实现。
// 通常不需要直接调用，使用 OpenEtcdLocker 或 NewLocker 即可。
func NewEtcdLocker(cli *etcdclient.Client) *EtcdLocker {
	return &EtcdLocker{client: cli}
}

// EtcdConfig 是创建 EtcdLocker 所需的连接配置。
type EtcdConfig struct {
	Addrs       []string
	CertFile    string
	KeyFile     string
	CAFile      string
	CallTimeout time.Duration
}

// OpenEtcdLocker 按配置创建 mini-etcd 客户端与 EtcdLocker。
// mini-etcd 服务端默认要求 mTLS，因此证书路径为必填项。
func OpenEtcdLocker(cfg EtcdConfig) (*EtcdLocker, error) {
	if len(cfg.Addrs) == 0 {
		return nil, errors.New("lock: etcd addrs is empty")
	}
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.CAFile == "" {
		return nil, errors.New("lock: etcd cert/key/ca files are required (mTLS)")
	}

	opts := []etcdclient.Option{
		etcdclient.WithMTLS(cfg.CertFile, cfg.KeyFile, cfg.CAFile),
	}
	if cfg.CallTimeout > 0 {
		opts = append(opts, etcdclient.WithCallTimeout(cfg.CallTimeout))
	}

	cli, err := etcdclient.New(cfg.Addrs, opts...)
	if err != nil {
		return nil, fmt.Errorf("lock: create etcd client: %w", err)
	}
	return NewEtcdLocker(cli), nil
}

// Close 关闭底层 mini-etcd 客户端；SDK 会先释放仍持有的 Mutex，再关闭所有连接。
func (el *EtcdLocker) Close() error {
	if el == nil || el.client == nil {
		return nil
	}
	return el.client.Close()
}

// Lock 尝试获取分布式锁，内部直接调用 mini-etcd SDK 的 Mutex.Lock。
// 竞争失败（ErrLockAlreadyHeld）映射为 ("", false, nil)，与 RedisLocker 语义一致。
func (el *EtcdLocker) Lock(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if el == nil || el.client == nil {
		return "", false, errors.New("lock: etcd locker is nil")
	}
	if ttl <= 0 {
		return "", false, fmt.Errorf("lock: etcd ttl must be positive, got %s", ttl)
	}

	// SDK Mutex.Lock 的 TTL 参数单位是秒且必须 >0，向上取整避免锁比调用方要求更早过期。
	ttlSeconds := int64((ttl + time.Second - 1) / time.Second)
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}

	mu := etcdclient.NewMutex(el.client, key)
	if err := mu.Lock(ctx, ttlSeconds); err != nil {
		if errors.Is(err, etcdclient.ErrLockAlreadyHeld) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("lock: etcd lock %q: %w", key, err)
	}

	token, err := randToken(16)
	if err != nil {
		// 极少见：token 生成失败时立即归还刚抢到的锁，避免泄漏到 TTL 结束。
		unlockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if unlockErr := mu.Unlock(unlockCtx); unlockErr != nil {
			log.Printf("lock: unlock etcd key %q after token generation failure: %v", key, unlockErr)
		}
		return "", false, err
	}

	el.held.Store(token, heldEtcdLock{key: key, mu: mu})
	return token, true, nil
}

// Unlock 释放分布式锁：按 token 找回 SDK Mutex 并调用其 Unlock（停止续租 + 撤销租约）。
// token 不存在或 key 不匹配时按幂等成功处理，不误释放其他锁。
func (el *EtcdLocker) Unlock(ctx context.Context, key string, token string) error {
	if el == nil || el.client == nil {
		return errors.New("lock: etcd locker is nil")
	}
	value, ok := el.held.Load(token)
	if !ok {
		return nil
	}
	entry := value.(heldEtcdLock)
	if entry.key != key {
		return nil
	}
	// 并发 Unlock 同一个 token 时只让一个调用真正释放 Mutex。
	if _, loaded := el.held.LoadAndDelete(token); !loaded {
		return nil
	}

	if err := entry.mu.Unlock(ctx); err != nil && !errors.Is(err, etcdclient.ErrLockNotHeld) {
		return fmt.Errorf("lock: etcd unlock %q: %w", key, err)
	}
	return nil
}
