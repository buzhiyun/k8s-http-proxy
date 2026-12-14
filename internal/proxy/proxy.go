// Package proxy 实现约定式路径转发：
//
//	http://gw/{namespace}/{service}/{port}/{rest...}
//	  → http://{service}.{namespace}.svc.cluster.local:{port}/{rest...}
//
// 前三段固定为 namespace、service 名、端口号，其余路径原样透传给后端。
package proxy

import (
	"bufio"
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

// CORSDecision 是网关对某次跨域请求的判定。
type CORSDecision struct {
	// Active 表示是否启用 CORS 控制；false 时后端自身的 CORS 头透传。
	Active bool
	// Allowed 表示该 Origin 是否放行。
	Allowed bool
	// Wildcard 表示放行时是否以 "*" 回应（否则回显具体 Origin）。
	Wildcard bool
}

// CORSFunc 就给定 Origin 给出跨域判定；nil 等价于恒为未启用。
type CORSFunc func(origin string) CORSDecision

// HandlerOptions 配置转发处理器。
type HandlerOptions struct {
	Dial            DialFunc
	Allow           AllowFunc
	CORS            CORSFunc // 跨域控制（nil = 不控制）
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
		Rewrite:        h.rewrite,
		Transport:      dualTransport{plain: plain, stream: stream},
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   h.errorHandler,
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

	// 跨域判定：仅当 CORS 控制启用且请求携带 Origin 时才接管。
	var cors *corsInfo
	if h.opts.CORS != nil {
		if origin := r.Header.Get("Origin"); origin != "" {
			d := h.opts.CORS(origin)
			if d.Active {
				cors = &corsInfo{origin: origin, allowed: d.Allowed, wildcard: d.Wildcard}
			}
		}
	}

	// 去掉三段前缀，后端只看到 Rest。
	r.URL.Path = t.Rest
	r.URL.RawPath = ""

	ri := requestInfo{target: t, originalPath: originalPath, cors: cors}
	ctx := context.WithValue(r.Context(), requestInfoKey{}, ri)
	rec := &statusRecorder{ResponseWriter: w}

	// 预检请求（OPTIONS + Access-Control-Request-Method）不透传后端，
	// 由网关直接应答；被拒时也由网关应答，后端无权放行名单外的 Origin。
	if cors != nil && isPreflight(r) {
		if cors.allowed {
			h.servePreflight(rec, r, cors)
			h.logAccess(r, originalPath, t, rec.status, time.Since(start))
		} else {
			h.fail(rec, r, http.StatusForbidden, "cross-origin not allowed: "+cors.origin)
			h.observe(t, http.StatusForbidden, 0)
		}
		return
	}

	h.rp.ServeHTTP(rec, r.WithContext(ctx))
	h.logAccess(r, originalPath, t, rec.status, time.Since(start))
}

// logAccess 记访问日志并上报指标。
func (h *Handler) logAccess(r *http.Request, path string, t Target, status int, d time.Duration) {
	h.opts.Logger.Info("access",
		"method", r.Method,
		"path", path,
		"target", t.String(),
		"status", status,
		"duration_ms", d.Milliseconds(),
		"remote", r.RemoteAddr,
	)
	h.observe(t, status, d)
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

// requestInfo 通过 context 传递给 rewrite / errorHandler / modifyResponse，
// 保证错误路径上仍能拿到原始请求路径、转发目标与跨域判定。
type requestInfo struct {
	target       Target
	originalPath string
	cors         *corsInfo
}

type requestInfoKey struct{}

// corsInfo 是网关对单个请求的跨域判定（nil = 未接管，透传后端 CORS 头）。
type corsInfo struct {
	origin   string
	allowed  bool
	wildcard bool
}

// isPreflight 判断是否为 CORS 预检请求。
func isPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
}

// servePreflight 直接应答预检请求，不透传后端。
func (h *Handler) servePreflight(rec *statusRecorder, r *http.Request, ci *corsInfo) {
	h.setCORSHeaders(rec.Header(), ci)
	if m := r.Header.Get("Access-Control-Request-Method"); m != "" {
		rec.Header().Set("Access-Control-Allow-Methods", m)
	}
	if hs := r.Header.Get("Access-Control-Request-Headers"); hs != "" {
		rec.Header().Set("Access-Control-Allow-Headers", hs)
	}
	rec.Header().Set("Access-Control-Max-Age", "86400")
	rec.WriteHeader(http.StatusNoContent)
}

// corsManagedHeaders 是网关接管时从后端响应剥离的 CORS 头，
// 避免与网关写入的值重复或冲突（重复的 Allow-Origin 会被浏览器判错）。
// Access-Control-Expose-Headers 不在列表中：仅声明额外可见响应头，
// 与网关的放行判定不冲突，保留后端自定义能力。
var corsManagedHeaders = []string{
	"Access-Control-Allow-Origin",
	"Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers",
	"Access-Control-Allow-Credentials",
	"Access-Control-Max-Age",
}

// modifyResponse 在网关接管跨域时改写后端响应头。
func (h *Handler) modifyResponse(res *http.Response) error {
	ri, _ := res.Request.Context().Value(requestInfoKey{}).(requestInfo)
	if ri.cors == nil {
		return nil // 未接管：后端自身的 CORS 头原样透传。
	}
	for _, k := range corsManagedHeaders {
		res.Header.Del(k)
	}
	if ri.cors.allowed {
		h.setCORSHeaders(res.Header, ri.cors)
	} else {
		// 名单外 Origin：剥离后端的放行头，由浏览器执行拦截。
		res.Header.Add("Vary", "Origin")
	}
	return nil
}

// setCORSHeaders 写入实际响应的 CORS 头（预检复用同一方法）。
func (h *Handler) setCORSHeaders(hdr http.Header, ci *corsInfo) {
	if ci.wildcard {
		hdr.Set("Access-Control-Allow-Origin", "*")
		return
	}
	hdr.Set("Access-Control-Allow-Origin", ci.origin)
	hdr.Set("Access-Control-Allow-Credentials", "true")
	hdr.Add("Vary", "Origin")
}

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

// Hijack 透传底层连接劫持。ReverseProxy 的 101 升级路径要求
// ResponseWriter 实现 http.Hijacker，不透传会导致所有 WebSocket
// 请求 502（"non-Hijacker ResponseWriter"）。
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("underlying ResponseWriter does not support Hijack")
	}
	return hj.Hijack()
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
