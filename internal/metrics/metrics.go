// Package metrics 提供零第三方依赖的 Prometheus 文本格式指标。
//
// 热路径（ObserveRequest）无锁：sync.Map + 原子计数，抓取时才快照排序。
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type routeKey struct {
	namespace string
	service   string
	port      int
	code      int
}

// routeStats 只含原子字段，可被多 goroutine 并发累加。
type routeStats struct {
	count      atomic.Int64
	durationNs atomic.Int64
}

// Registry 聚合按路由（ns/svc/port）与状态码维度的请求数和时延。
type Registry struct {
	routes  sync.Map // routeKey -> *routeStats
	started time.Time
}

// NewRegistry 创建指标注册表。
func NewRegistry() *Registry {
	return &Registry{started: time.Now()}
}

// ObserveRequest 记录一次请求，实现 proxy.Observer。
func (r *Registry) ObserveRequest(namespace, service string, port, status int, duration time.Duration) {
	k := routeKey{namespace: namespace, service: service, port: port, code: status}
	v, _ := r.routes.LoadOrStore(k, &routeStats{})
	st := v.(*routeStats)
	st.count.Add(1)
	st.durationNs.Add(int64(duration))
}

// ServeHTTP 以 Prometheus 文本格式输出指标。
func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	type entry struct {
		key        routeKey
		count      int64
		durationNs int64
	}
	var entries []entry
	r.routes.Range(func(key, val any) bool {
		st := val.(*routeStats)
		entries = append(entries, entry{
			key:        key.(routeKey),
			count:      st.count.Load(),
			durationNs: st.durationNs.Load(),
		})
		return true
	})
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].key, entries[j].key
		if a.namespace != b.namespace {
			return a.namespace < b.namespace
		}
		if a.service != b.service {
			return a.service < b.service
		}
		if a.port != b.port {
			return a.port < b.port
		}
		return a.code < b.code
	})

	var b strings.Builder
	b.WriteString("# HELP k8s_http_proxy_requests_total Total proxied requests by target and status code.\n")
	b.WriteString("# TYPE k8s_http_proxy_requests_total counter\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "k8s_http_proxy_requests_total{namespace=%q,service=%q,port=%q,code=%q} %d\n",
			e.key.namespace, e.key.service, strconv.Itoa(e.key.port), strconv.Itoa(e.key.code), e.count)
	}
	b.WriteString("# HELP k8s_http_proxy_request_duration_seconds Request duration by target.\n")
	b.WriteString("# TYPE k8s_http_proxy_request_duration_seconds summary\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "k8s_http_proxy_request_duration_seconds_sum{namespace=%q,service=%q,port=%q} %v\n",
			e.key.namespace, e.key.service, strconv.Itoa(e.key.port), time.Duration(e.durationNs).Seconds())
		fmt.Fprintf(&b, "k8s_http_proxy_request_duration_seconds_count{namespace=%q,service=%q,port=%q} %d\n",
			e.key.namespace, e.key.service, strconv.Itoa(e.key.port), e.count)
	}
	b.WriteString("# HELP k8s_http_proxy_uptime_seconds Gateway process uptime.\n")
	b.WriteString("# TYPE k8s_http_proxy_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "k8s_http_proxy_uptime_seconds %v\n", time.Since(r.started).Seconds())

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
