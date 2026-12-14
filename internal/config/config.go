// Package config 加载与热更新网关运行时配置（namespace 白名单）。
//
// 配置为 JSON 文件（k8s 中以 ConfigMap 挂载）：
//
//	{
//	  "allowAll": false,
//	  "allowNamespaces": ["stg1", "prod"],
//	  "corsAllowOrigins": ["https://console.example.intra"]
//	}
package config

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync/atomic"
	"time"
)

// Config 是网关运行时配置。
type Config struct {
	// AllowAll 为 true 时跳过白名单，放行所有 namespace。
	AllowAll bool `json:"allowAll"`
	// AllowNamespaces 是允许经网关访问的 namespace 列表。
	AllowNamespaces []string `json:"allowNamespaces"`
	// CORSAllowOrigins 是允许跨域访问网关的 Origin 列表（如
	// "https://console.example.intra"）；"*" 表示放行任意 Origin。
	// 为空（缺省）表示不启用 CORS 控制，后端自身的 CORS 头原样透传。
	CORSAllowOrigins []string `json:"corsAllowOrigins"`
}

// Allowed 判断 namespace 是否放行。nil 接收者（配置未加载）一律拒绝（fail closed）。
func (c *Config) Allowed(namespace string) bool {
	if c == nil {
		return false
	}
	if c.AllowAll {
		return true
	}
	return slices.Contains(c.AllowNamespaces, namespace)
}

// CORSEnabled 表示是否启用 CORS 控制（corsAllowOrigins 非空）。
// 未启用时跨域请求不做任何处理，后端自身的 CORS 头原样透传。
func (c *Config) CORSEnabled() bool {
	return c != nil && len(c.CORSAllowOrigins) > 0
}

// CORSAllowed 判断 origin 是否允许跨域访问。第二个返回值表示是否按
// 通配 "*" 回应（此时不能带凭证）；未启用时一律返回 (false, false)。
func (c *Config) CORSAllowed(origin string) (allowed, wildcard bool) {
	if c == nil || origin == "" {
		return false, false
	}
	if slices.Contains(c.CORSAllowOrigins, "*") {
		return true, true
	}
	return slices.Contains(c.CORSAllowOrigins, origin), false
}

// Store 负责加载配置文件并以原子方式发布当前配置。
type Store struct {
	path   string
	logger *slog.Logger
	cur    atomic.Pointer[Config]
	mtime  atomic.Int64
	loaded atomic.Bool
}

// NewStore 创建配置存储。
func NewStore(path string, logger *slog.Logger) *Store {
	if logger == nil {
		logger = slog.Default()
	}
	return &Store{path: path, logger: logger}
}

// Load 读取并解析配置文件，成功后原子替换当前配置。
func (s *Store) Load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	fi, err := os.Stat(s.path)
	if err != nil {
		return fmt.Errorf("stat config: %w", err)
	}
	s.cur.Store(&c)
	s.mtime.Store(fi.ModTime().UnixNano())
	s.loaded.Store(true)
	s.logger.Info("config loaded",
		"allowAll", c.AllowAll,
		"allowNamespaces", fmt.Sprint(c.AllowNamespaces),
		"corsAllowOrigins", fmt.Sprint(c.CORSAllowOrigins),
	)
	return nil
}

// Current 返回当前配置；未加载过时返回 nil（Allowed 将拒绝一切）。
func (s *Store) Current() *Config {
	return s.cur.Load()
}

// Loaded 表示是否成功加载过至少一次配置（就绪探针依据）。
func (s *Store) Loaded() bool {
	return s.loaded.Load()
}

// StartPolling 每 interval 检查一次配置文件 mtime，变化则重新加载；
// 重新加载失败时保留旧配置并记日志。ConfigMap 卷更新最长有约 1 分钟的
// kubelet 同步延迟，叠加本轮询即为配置生效延迟。
func (s *Store) StartPolling(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				fi, err := os.Stat(s.path)
				if err != nil || fi.ModTime().UnixNano() == s.mtime.Load() {
					continue
				}
				if err := s.Load(); err != nil {
					s.logger.Error("config reload failed, keeping previous", "error", err)
				}
			}
		}
	}()
}
