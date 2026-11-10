// Package proxy 实现约定式路径转发：
//
//	http://gw/{namespace}/{service}/{port}/{rest...}
//	  → http://{service}.{namespace}.svc.cluster.local:{port}/{rest...}
//
// 前三段固定为 namespace、service 名、端口号，其余路径原样透传给后端。
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxLabelLength 是 k8s DNS-1123 label 的最大长度。
const maxLabelLength = 63

var dnsLabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ErrBadPath 表示请求路径不符合三段式约定。
var ErrBadPath = errors.New("request path must match /{namespace}/{service}/{port}/...")

// Target 是从请求路径解析出的转发目标。
type Target struct {
	Namespace string
	Service   string
	Port      int
	// Rest 是去掉 /{ns}/{svc}/{port} 三段后的剩余路径，始终以 "/" 开头。
	Rest string
}

// String 返回目标的可读形式，用于日志。
func (t Target) String() string {
	return fmt.Sprintf("%s/%s:%d", t.Namespace, t.Service, t.Port)
}

// ParsePath 把请求路径解析为转发目标。
//
// 解析基于 r.URL.Path（已解码）。namespace / service 段出现任何非
// DNS-1123 字符都会被校验拒绝，因此不存在路径片段注入后端地址的风险；
// rest 段由标准库重新编码后透传。
func ParsePath(path string) (Target, error) {
	if !strings.HasPrefix(path, "/") {
		return Target{}, ErrBadPath
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 4)
	if len(parts) < 3 {
		return Target{}, ErrBadPath
	}
	ns, svc, portStr := parts[0], parts[1], parts[2]
	if !validLabel(ns) || !validLabel(svc) {
		return Target{}, ErrBadPath
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return Target{}, ErrBadPath
	}
	rest := "/"
	if len(parts) == 4 && parts[3] != "" {
		rest = "/" + parts[3]
	}
	return Target{Namespace: ns, Service: svc, Port: port, Rest: rest}, nil
}

func validLabel(s string) bool {
	return len(s) > 0 && len(s) <= maxLabelLength && dnsLabelRe.MatchString(s)
}

// DefaultDial 使用短名 {svc}.{ns}:{port} 寻址，依赖 Pod 的
// /etc/resolv.conf search 列表（dnsPolicy: ClusterFirst，k8s 默认）
// 自动补全为集群内 FQDN——对任意集群 DNS 域（未必是 cluster.local）
// 直接可用，无需任何配置。Service 不存在时同样表现为 NXDOMAIN，
// 由 errorHandler 转为 404。
func DefaultDial() DialFunc {
	return func(t Target) (string, string) {
		return "http", fmt.Sprintf("%s.%s:%d", t.Service, t.Namespace, t.Port)
	}
}

// Observer 接收每个请求的指标观测（可为 nil）。
type Observer interface {
	ObserveRequest(namespace, service string, port, status int, duration time.Duration)
}

// DialFunc 决定转发目标的 scheme 与 host。生产环境返回集群内短名，测试可注入。
type DialFunc func(t Target) (scheme, host string)

// AllowFunc 判断 namespace 是否在白名单内。
type AllowFunc func(namespace string) bool

// HandlerOptions 配置转发处理器。
type HandlerOptions struct {
	Dial            DialFunc
	Allow           AllowFunc
	Logger          *slog.Logger
	Observer        Observer
	PlainTransport  http.RoundTripper // 普通 HTTP 请求（有超时回收）
	StreamTransport http.RoundTripper // Upgrade/长连接请求（不设空闲超时）
}

// Handler 是约定式路径转发的 http.Handler。
type Handler struct {
	opts HandlerOptions
	rp   *httputil.ReverseProxy
}

// NewHandler 构造转发处理器。未提供的选项使用安全默认值
// （Allow 缺省时拒绝一切，fail closed）。
func NewHandler(opts HandlerOptions) *Handler {
	if opts.Dial == nil {
		opts.Dial = DefaultDial()
	}
	if opts.Allow == nil {
		opts.Allow = func(string) bool { return false }
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	plain := opts.PlainTransport
	if plain == nil {
		plain = defaultPlainTransport()
	}
	stream := opts.StreamTransport
	if stream == nil {
		stream = defaultStreamTransport()
	}
	h := &Handler{opts: opts}
	h.rp = &httputil.ReverseProxy{
		Rewrite:      h.rewrite,
		Transport:    dualTransport{plain: plain, stream: stream},
		ErrorHandler: h.errorHandler,
	}
	return h
}

// ServeHTTP 实现 http.Handler。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	originalPath := r.URL.Path

	t, err := ParsePath(r.URL.Path)
	if err != nil {
		h.fail(w, r, http.StatusBadRequest,
			"invalid request path: expect /{namespace}/{service}/{port}/...")
		h.observe(Target{}, http.StatusBadRequest, 0)
		return
	}
	if !h.opts.Allow(t.Namespace) {
		h.fail(w, r, http.StatusNotFound, "namespace not allowed: "+t.Namespace)
		h.observe(t, http.StatusNotFound, 0)
		return
	}

	// 去掉三段前缀，后端只看到 Rest。
	r.URL.Path = t.Rest
	r.URL.RawPath = ""

	ri := requestInfo{target: t, originalPath: originalPath}
	ctx := context.WithValue(r.Context(), requestInfoKey{}, ri)
	rec := &statusRecorder{ResponseWriter: w}
	h.rp.ServeHTTP(rec, r.WithContext(ctx))

	duration := time.Since(start)
	h.opts.Logger.Info("access",
		"method", r.Method,
		"path", originalPath,
		"target", t.String(),
		"status", rec.status,
		"duration_ms", duration.Milliseconds(),
		"remote", r.RemoteAddr,
	)
	h.observe(t, rec.status, duration)
}

func (h *Handler) rewrite(pr *httputil.ProxyRequest) {
	ri, _ := pr.In.Context().Value(requestInfoKey{}).(requestInfo)
	if ri.target.Namespace == "" {
		return // 不可能到达：requestInfo 总是由 ServeHTTP 放入 context。
	}
	scheme, host := h.opts.Dial(ri.target)
	// target 的 Path 为空 → 出站路径保留（已被改写为 Rest 的）请求路径。
	pr.SetURL(&url.URL{Scheme: scheme, Host: host})
	// 设置 X-Forwarded-For / X-Forwarded-Host / X-Forwarded-Proto，
	// 并把 Host 头重写为后端地址（SetURL 会清空 Out.Host）。
	pr.SetXForwarded()
}

func (h *Handler) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	// 客户端已断开，无需也无法写出响应。
	if errors.Is(err, context.Canceled) {
		return
	}
	status := http.StatusBadGateway
	msg := "upstream unavailable"
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		// Service 名不存在（集群 DNS 返回 NXDOMAIN）。
		status = http.StatusNotFound
		msg = "service not found"
	}
	h.fail(w, r, status, msg)
}

// fail 写错误响应并记录 WARN 日志。指标由调用方统一计数，这里不重复
// observe（出错请求由 ServeHTTP 的收尾路径恰好计数一次）。
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, status int, msg string) {
	ri, _ := r.Context().Value(requestInfoKey{}).(requestInfo)
	t, path := ri.target, ri.originalPath
	if path == "" {
		// 早期失败（路径不合法 / 白名单拒绝）：尚未进入转发，当前路径即原始路径。
		path = r.URL.Path
		t, _ = ParsePath(path)
	}
	targetStr := t.String()
	if t.Namespace == "" {
		targetStr = "-"
	}
	h.opts.Logger.Warn("request failed",
		"method", r.Method,
		"path", path,
		"target", targetStr,
		"status", status,
		"error", msg,
		"remote", r.RemoteAddr,
	)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	fmt.Fprintln(w, msg)
}

func (h *Handler) observe(t Target, status int, d time.Duration) {
	if h.opts.Observer != nil {
		h.opts.Observer.ObserveRequest(t.Namespace, t.Service, t.Port, status, d)
	}
}

// requestInfo 通过 context 传递给 rewrite / errorHandler，
// 保证错误路径上仍能拿到原始请求路径与转发目标。
type requestInfo struct {
	target       Target
	originalPath string
}

type requestInfoKey struct{}

// statusRecorder 记录最终响应状态码（供日志与指标）。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// dualTransport 按请求头选择传输：带 Upgrade 语义的请求走无超时通道，
// 普通请求走有空闲回收的通道。WebSocket / SSE 长连接因此不会被掐断。
type dualTransport struct {
	plain  http.RoundTripper
	stream http.RoundTripper
}

func (d dualTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if isUpgradeRequest(req) {
		return d.stream.RoundTrip(req)
	}
	return d.plain.RoundTrip(req)
}

func isUpgradeRequest(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" &&
		headerContainsToken(r.Header.Get("Connection"), "Upgrade")
}

func headerContainsToken(header, token string) bool {
	for part := range strings.SplitSeq(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

func defaultPlainTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   256,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
}

func defaultStreamTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     0, // 长连接不做空闲回收
	}
}
