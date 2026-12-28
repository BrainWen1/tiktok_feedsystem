package lock

import (
	"errors"
	"fmt"
	"strings"

	"feedsystem/internal/infra/cache"
)

const (
	BackendRedis = "redis"
	BackendEtcd  = "etcd"
)

// NewLocker 根据 LOCK_BACKEND 配置创建对应的锁实现。
// 返回的 ClosableLocker 支持在进程退出时统一 Close。
func NewLocker(backend string, redisCache *cache.RedisCache, etcdCfg EtcdConfig) (ClosableLocker, error) {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", BackendRedis:
		if redisCache == nil {
			return nil, errors.New("lock: redis cache is nil")
		}
		return NewRedisLocker(redisCache), nil
	case BackendEtcd:
		return OpenEtcdLocker(etcdCfg)
	default:
		return nil, fmt.Errorf("lock: unsupported backend %q (want %q or %q)", backend, BackendRedis, BackendEtcd)
	}
}
