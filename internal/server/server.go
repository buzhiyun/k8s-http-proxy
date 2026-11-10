// Package server 组装 HTTP 服务：业务转发 + 运维端点。
package server

import (
	"net/http"
	"time"

	"k8s-http-proxy/internal/config"
	"k8s-http-proxy/internal/metrics"
)

// Options 配置 HTTP 服务。
type Options struct {
	Addr    string
	Proxy   http.Handler
	Store   *config.Store
	Metrics *metrics.Registry
}

// New 组装 http.Server：
//
//	/healthz  存活探针（始终 200）
//	/readyz   就绪探针（配置成功加载后才 200）
//	/metrics  Prometheus 指标
//	/         业务流量 → 转发处理器
func New(o Options) *http.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if o.Store == nil || !o.Store.Loaded() {
			http.Error(w, "config not loaded", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	if o.Metrics != nil {
		mux.Handle("/metrics", o.Metrics)
	}

	mux.Handle("/", o.Proxy)

	return &http.Server{
		Addr:              o.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
}
