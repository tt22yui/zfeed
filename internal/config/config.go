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
	// AccessToken 可选访问令牌。为空表示完全开放（默认）。
	AccessToken string
}

// Load 读取环境变量。除日志级别非法外不应失败。
func Load() Config {
	cfg := Config{
		Port:        envOr("ZFEED_PORT", "9080"),
		DataDir:     envOr("ZFEED_DATA_DIR", "/data"),
		AccessToken: strings.TrimSpace(os.Getenv("ZFEED_ACCESS_TOKEN")),
		LogLevel:    parseLevel(envOr("ZFEED_LOG_LEVEL", "info")),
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
// token 只输出 on/off，绝不输出令牌本身。
func (c Config) String() string {
	return fmt.Sprintf("port=%s data=%s level=%s token=%s",
		c.Port, c.DataDir, c.LogLevel, c.TokenState())
}

// TokenEnabled 表示访问令牌已启用（所有请求需带令牌，/healthz 除外）。
func (c Config) TokenEnabled() bool { return c.AccessToken != "" }

// TokenState 返回 on/off，供日志输出。
func (c Config) TokenState() string {
	if c.TokenEnabled() {
		return "on"
	}
	return "off"
}
