// k8s-http-proxy: 约定式路径转发网关。
//
//	http://gw:8080/{namespace}/{service}/{port}/{rest...}
//	  → http://{service}.{namespace}.svc.cluster.local:{port}/{rest...}
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s-http-proxy/internal/config"
	"k8s-http-proxy/internal/metrics"
	"k8s-http-proxy/internal/proxy"
	"k8s-http-proxy/internal/server"
)

func main() {
	var (
		addr      = flag.String("addr", ":8080", "listen address")
		cfgPath   = flag.String("config", "/etc/k8s-http-proxy/config.json", "config file path (ConfigMap mount)")
		pollEvery = flag.Duration("config-poll", 10*time.Second, "config file poll interval")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	store := config.NewStore(*cfgPath, logger)
	if err := store.Load(); err != nil {
		// fail closed：不阻止进程启动（探针照常工作），但 readyz 为 false、
		// 白名单拒绝一切；修复配置后轮询自动恢复。
		logger.Error("initial config load failed", "error", err, "path", *cfgPath)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	store.StartPolling(ctx, *pollEvery)

	reg := metrics.NewRegistry()
	proxyHandler := proxy.NewHandler(proxy.HandlerOptions{
		Dial:  proxy.DefaultDial(),
		Allow: func(ns string) bool { return store.Current().Allowed(ns) },
		CORS: func(origin string) proxy.CORSDecision {
			cfg := store.Current()
			allowed, wildcard := cfg.CORSAllowed(origin)
			return proxy.CORSDecision{Active: cfg.CORSEnabled(), Allowed: allowed, Wildcard: wildcard}
		},
		Logger:   logger,
		Observer: reg,
	})

	srv := server.New(server.Options{
		Addr:    *addr,
		Proxy:   proxyHandler,
		Store:   store,
		Metrics: reg,
	})

	go func() {
		logger.Info("gateway listening",
			"addr", *addr,
			"configPath", *cfgPath,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server exited", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Shutdown 不关闭活跃连接，WebSocket 有 15s 排空窗口。
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
	}
}
