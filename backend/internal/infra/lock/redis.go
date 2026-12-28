package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"feedsystem/internal/infra/cache"
	"time"

	"github.com/redis/go-redis/v9"
)

type RedisLocker struct {
	cache *cache.RedisCache
}

func NewRedisLocker(cache *cache.RedisCache) *RedisLocker {
	return &RedisLocker{
		cache: cache,
	}
}

// Close 调用 RedisCache 的 Close 方法关闭 Redis 连接即可，改方法内部会正确处理重复关闭
func (rl *RedisLocker) Close() error {
	return rl.cache.Close()
}

// IsEnabled 判断锁是否启用
func (rl *RedisLocker) IsEnabled() bool {
	return rl.cache.IsEnabled()
}

// Lock 尝试获取分布式锁，返回锁的token和是否成功获取锁
func (rl *RedisLocker) Lock(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if !rl.IsEnabled() {
		return "", false, nil // 缓存禁用，不加锁，由上层直接回源数据库
	}
	// 生成随机token作为锁的值
	token, err := randToken(16)
	if err != nil {
		return "", false, err
	}
	// 尝试使用SETNX命令设置锁，成功则返回token和true，失败则返回false
	ok, err := rl.cache.Client().SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	return token, true, nil
}

// unlockScript 是一个Lua脚本，用于在释放锁时检查锁的值是否与token匹配，如果匹配则删除锁，否则不做任何操作
var unlockScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
else
  return 0
end
`)

// Unlock 释放分布式锁，只有当锁的值与token匹配时才会释放锁
func (rl *RedisLocker) Unlock(ctx context.Context, key string, token string) error {
	if !rl.IsEnabled() {
		return nil // 缓存禁用，跳过解锁
	}
	// 使用Lua脚本原子性地检查锁的值是否与token匹配，如果匹配则删除锁，否则不做任何操作
	_, err := unlockScript.Run(ctx, rl.cache.Client(), []string{key}, token).Result()
	return err
}

// 工具函数：randToken 生成随机token字符串
func randToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
