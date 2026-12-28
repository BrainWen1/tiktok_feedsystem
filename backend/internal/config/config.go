package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"feedsystem/internal/utils/logger"

	"github.com/joho/godotenv"
)

const (
	// DefaultStorageRoot 持久化存储根目录默认值：用户上传资产 + 项目内置静态资源，需要备份
	DefaultStorageRoot = "./assets"
	// DefaultRuntimeRoot 运行时目录默认值：日志、pid、一次性临时文件，容器重建可直接清空
	DefaultRuntimeRoot = "./.run"
)

type Config struct {
	DB_dsn string

	Redis_addr     string
	Redis_password string
	Redis_db       int

	// Lock_backend 分布式锁后端：redis（默认）或 etcd
	Lock_backend string
	// Etcd 相关配置（Lock_backend=etcd 时使用，mini-etcd 要求 mTLS）
	Etcd_addrs        []string
	Etcd_cert_file    string
	Etcd_key_file     string
	Etcd_ca_file      string
	Etcd_call_timeout time.Duration

	MQ_Host     string
	MQ_Port     int
	MQ_Username string
	MQ_Password string

	JWT_secret      string
	JWT_expire_hour int

	// CORS_allow_origins 允许跨域携带凭证的来源白名单，从 CORS_ALLOW_ORIGINS 读取（逗号分隔）
	CORS_allow_origins []string

	// StorageRoot 持久化存储根目录，存放用户上传资产与项目内置静态资源。
	// 该目录需要备份，后续可整体迁移到 OSS/MinIO 等对象存储。
	StorageRoot string
	// RuntimeRoot 程序运行时目录，存放日志、pid、一次性临时文件。
	// 容器/机器重建时可直接清空，禁止存放任何用户持久上传资源。
	RuntimeRoot string
}

// resolveRoot 归一化目录配置：空值回退默认目录，并清理多余路径分隔符。
func resolveRoot(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	return filepath.Clean(raw)
}

// resolveLockBackend 归一化锁后端配置：空值回退 redis，其余转小写。
func resolveLockBackend(raw string) string {
	backend := strings.ToLower(strings.TrimSpace(raw))
	if backend == "" {
		return "redis"
	}
	return backend
}

// splitCSV 解析逗号分隔配置，去掉空白项；空字符串返回空切片
func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if v := strings.TrimSpace(part); v != "" {
			result = append(result, v)
		}
	}
	return result
}

var AppConfig Config // 全局配置对象

func LoadConfig() error {
	// 尝试读取环境变量
	configPath := os.Getenv("CONFIG_PATH")
	if configPath == "" {
		configPath = "configs/.env.dev" // 默认路径
	}
	logger.Info("loading config", logger.String("path", configPath))

	err := godotenv.Load(configPath)
	if err != nil {
		logger.Fatal("error loading config file", logger.String("path", configPath), logger.Err(err))
		return err
	} else {
		logger.Info("successfully loaded config file", logger.String("path", configPath))
	}

	// string字段
	AppConfig = Config{
		DB_dsn:             os.Getenv("MYSQL_DSN"),
		Redis_addr:         os.Getenv("REDIS_ADDR"),
		Redis_password:     os.Getenv("REDIS_PASSWORD"),
		Lock_backend:       resolveLockBackend(os.Getenv("LOCK_BACKEND")),
		Etcd_addrs:         splitCSV(os.Getenv("ETCD_ADDRS")),
		Etcd_cert_file:     strings.TrimSpace(os.Getenv("ETCD_CERT_FILE")),
		Etcd_key_file:      strings.TrimSpace(os.Getenv("ETCD_KEY_FILE")),
		Etcd_ca_file:       strings.TrimSpace(os.Getenv("ETCD_CA_FILE")),
		JWT_secret:         os.Getenv("JWT_SECRET"),
		MQ_Host:            os.Getenv("MQ_HOST"),
		MQ_Username:        os.Getenv("MQ_USERNAME"),
		MQ_Password:        os.Getenv("MQ_PASSWORD"),
		CORS_allow_origins: splitCSV(os.Getenv("CORS_ALLOW_ORIGINS")),
		StorageRoot:        resolveRoot(os.Getenv("STORAGE_ROOT"), DefaultStorageRoot),
		RuntimeRoot:        resolveRoot(os.Getenv("RUNTIME_ROOT"), DefaultRuntimeRoot),
	}

	// 两个根目录职责必须分离：StorageRoot 存放需要备份的用户资产，
	// RuntimeRoot 存放可随时清空的运行时文件，启动时打印便于确认部署路径。
	logger.Info("storage roots configured",
		logger.String("storage_root", AppConfig.StorageRoot),
		logger.String("runtime_root", AppConfig.RuntimeRoot))

	// 白名单为空时不允许任何跨域携带凭证请求，避免退化成 AllowOrigins=*
	if len(AppConfig.CORS_allow_origins) == 0 {
		logger.Warn("CORS_ALLOW_ORIGINS is empty, cross-origin requests will be rejected")
	} else {
		logger.Info("CORS allowed origins", logger.Any("origins", AppConfig.CORS_allow_origins))
	}

	// int字段
	redisDBStr := os.Getenv("REDIS_DB")
	redisDB := 0
	if redisDBStr != "" {
		val, e := strconv.Atoi(redisDBStr)
		if e != nil {
			// 配置非法时回退默认值，但必须留下日志，避免静默吞掉解析错误
			logger.Warn("invalid REDIS_DB, using default", logger.String("value", redisDBStr), logger.Int("default", redisDB), logger.Err(e))
		} else {
			redisDB = val
		}
	}
	AppConfig.Redis_db = redisDB

	// etcd 调用超时（带默认值的 duration 字段）：默认 3s，解析失败时回退默认值并告警
	etcdCallTimeout := 3 * time.Second
	if raw := strings.TrimSpace(os.Getenv("ETCD_CALL_TIMEOUT")); raw != "" {
		if d, e := time.ParseDuration(raw); e != nil || d <= 0 {
			logger.Warn("invalid ETCD_CALL_TIMEOUT, using default",
				logger.String("value", raw), logger.Duration("default", etcdCallTimeout), logger.Err(e))
		} else {
			etcdCallTimeout = d
		}
	}
	AppConfig.Etcd_call_timeout = etcdCallTimeout

	jwtExpStr := os.Getenv("JWT_EXPIRE_HOUR")
	jwtExpHour := 24 // 默认24小时
	if jwtExpStr != "" {
		val, e := strconv.Atoi(jwtExpStr)
		if e != nil {
			logger.Warn("invalid JWT_EXPIRE_HOUR, using default", logger.String("value", jwtExpStr), logger.Int("default", jwtExpHour), logger.Err(e))
		} else {
			jwtExpHour = val
		}
	}
	AppConfig.JWT_expire_hour = jwtExpHour

	mqPortStr := os.Getenv("MQ_PORT")
	mqPort := 5672 // 默认5672
	if mqPortStr != "" {
		val, e := strconv.Atoi(mqPortStr)
		if e != nil {
			logger.Warn("invalid MQ_PORT, using default", logger.String("value", mqPortStr), logger.Int("default", mqPort), logger.Err(e))
		} else {
			mqPort = val
		}
	}
	AppConfig.MQ_Port = mqPort

	return nil
}
