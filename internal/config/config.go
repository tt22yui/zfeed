// Package config 从环境变量读取运行配置。
// 全部使用 ZFEED_ 前缀，未设置时取默认值，不依赖任何配置文件。
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	// Port 监听端口，默认 9080。
	Port string
	// DataDir 唯一需要持久化的目录，默认 /data。
	DataDir string
	// LogLevel debug / info / warn / error。
	LogLevel slog.Level
}

// Load 读取环境变量。除日志级别非法外不应失败。
func Load() Config {
	cfg := Config{
		Port:     envOr("ZFEED_PORT", "9080"),
		DataDir:  envOr("ZFEED_DATA_DIR", "/data"),
		LogLevel: parseLevel(envOr("ZFEED_LOG_LEVEL", "info")),
	}
	return cfg
}

func (c Config) DBPath() string { return filepath.Join(c.DataDir, "zfeed.db") }
func (c Config) Addr() string   { return ":" + c.Port }

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// String 便于日志输出，不含敏感字段。
//
// 配置里已经没有敏感项（访问令牌那条路整个删掉了，见 PLAN §1「不做登录」），
// 所以这里可以放心把全部字段原样打出来，运维看启动日志就能确认端口与数据目录。
func (c Config) String() string {
	return fmt.Sprintf("port=%s data=%s level=%s", c.Port, c.DataDir, c.LogLevel)
}
