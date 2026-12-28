package lock

import (
	"context"
	"time"
)

// Locker 锁接口
type Locker interface {
	// 加锁
	// 参数：
	//   - ctx: 上下文
	//   - key: 锁的键
	//   - ttl: 锁的过期时间
	// 返回值：
	//   - token: 锁的token，用于解锁时验证
	//   - ok: 是否成功获取锁
	//   - err: 错误信息
	Lock(context.Context, string, time.Duration) (string, bool, error)
	// 解锁
	// 参数：
	//   - ctx: 上下文
	//   - key: 锁的键
	//   - token: 锁的token
	// 返回值：
	//   - err: 错误信息
	Unlock(context.Context, string, string) error
}

// ClosableLocker 是带资源关闭能力的锁实现。
// 由工厂创建（如 NewLocker）返回，供 main / worker 在退出时释放连接。
type ClosableLocker interface {
	Locker
	Close() error
}

// 错误语义
