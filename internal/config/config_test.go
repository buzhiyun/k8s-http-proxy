package config

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAllowed(t *testing.T) {
	var nilCfg *Config
	if nilCfg.Allowed("stg1") {
		t.Error("nil config must fail closed")
	}

	c := &Config{AllowNamespaces: []string{"stg1", "prod"}}
	if !c.Allowed("stg1") || !c.Allowed("prod") {
		t.Error("listed namespaces should be allowed")
	}
	if c.Allowed("kube-system") || c.Allowed("") {
		t.Error("unlisted namespaces should be denied")
	}

	all := &Config{AllowAll: true}
	if !all.Allowed("anything") {
		t.Error("AllowAll must allow everything")
	}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func writeConfig(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeConfig(t, path, `{"allowAll": false, "allowNamespaces": ["stg1"]}`, time.Now())

	s := NewStore(path, quietLogger())
	if s.Loaded() {
		t.Error("not loaded yet")
	}
	if err := s.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if !s.Loaded() {
		t.Error("should be loaded")
	}
	if !s.Current().Allowed("stg1") || s.Current().Allowed("prod") {
		t.Error("unexpected allowlist state")
	}
}

func TestLoadInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeConfig(t, path, `{not json`, time.Now())

	s := NewStore(path, quietLogger())
	if err := s.Load(); err == nil {
		t.Fatal("invalid JSON must fail")
	}
	if s.Loaded() {
		t.Error("failed load must not mark store loaded")
	}
}

func TestPollReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	base := time.Now()
	writeConfig(t, path, `{"allowNamespaces": ["stg1"]}`, base)

	s := NewStore(path, quietLogger())
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}

	s.StartPolling(t.Context(), 20*time.Millisecond)

	// 更新白名单；mtime 显式推后 1s，避免同 mtime 被跳过。
	writeConfig(t, path, `{"allowNamespaces": ["stg1", "prod"]}`, base.Add(time.Second))

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s.Current().Allowed("prod") {
			return // 重载成功
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("config was not reloaded within deadline")
}
