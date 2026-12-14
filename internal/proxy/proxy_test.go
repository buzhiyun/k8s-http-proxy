package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDefaultDial(t *testing.T) {
	scheme, host := DefaultDial()(Target{Namespace: "stg1", Service: "svc-a", Port: 8080})
	if scheme != "http" {
		t.Errorf("scheme = %q, want http", scheme)
	}
	// 短名 {svc}.{ns}:{port}，由 Pod resolv.conf 的 search 列表补全。
	if host != "svc-a.stg1:8080" {
		t.Errorf("host = %q, want svc-a.stg1:8080", host)
	}
}

func TestParsePath(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		want    Target
		wantErr bool
	}{
		{
			name: "full path",
			path: "/ns1/svc-a/8080/api/users",
			want: Target{Namespace: "ns1", Service: "svc-a", Port: 8080, Rest: "/api/users"},
		},
		{
			name: "no rest",
			path: "/ns1/svc-a/8080",
			want: Target{Namespace: "ns1", Service: "svc-a", Port: 8080, Rest: "/"},
		},
		{
			name: "trailing slash only",
			path: "/ns1/svc-a/8080/",
			want: Target{Namespace: "ns1", Service: "svc-a", Port: 8080, Rest: "/"},
		},
		{
			name: "rest keeps trailing slash",
			path: "/ns1/svc-a/8080/a/b/",
			want: Target{Namespace: "ns1", Service: "svc-a", Port: 8080, Rest: "/a/b/"},
		},
		{name: "root", path: "/", wantErr: true},
		{name: "two segments", path: "/ns1/svc-a", wantErr: true},
		{name: "empty", path: "", wantErr: true},
		{name: "no leading slash", path: "ns1/svc-a/8080", wantErr: true},
		{name: "uppercase namespace", path: "/NS1/svc/8080", wantErr: true},
		{name: "dot in service", path: "/ns1/svc.x/8080", wantErr: true},
		{name: "underscore in service", path: "/ns1/svc_x/8080", wantErr: true},
		{name: "slash in namespace", path: "/ns/1/svc/8080", wantErr: true},
		{name: "port zero", path: "/ns1/svc/0", wantErr: true},
		{name: "port negative", path: "/ns1/svc/-1", wantErr: true},
		{name: "port too big", path: "/ns1/svc/70000", wantErr: true},
		{name: "port not numeric", path: "/ns1/svc/http", wantErr: true},
		{
			name:    "port segment with rest",
			path:    "/ns1/svc/8080x/api",
			want:    Target{Namespace: "ns1", Service: "svc", Port: 0},
			wantErr: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParsePath(c.path)
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func allowAll(string) bool { return true }

// corsAllow 构造测试用 CORS 判定函数：非空 origins 即启用，"*" 为通配。
func corsAllow(origins ...string) CORSFunc {
	return func(origin string) CORSDecision {
		for _, o := range origins {
			if o == "*" {
				return CORSDecision{Active: true, Allowed: true, Wildcard: true}
			}
			if o == origin {
				return CORSDecision{Active: true, Allowed: true}
			}
		}
		return CORSDecision{Active: true}
	}
}

func newTestGateway(t *testing.T, backendURL string, allow AllowFunc) *httptest.Server {
	t.Helper()
	return newTestGatewayOpt(t, backendURL, allow, nil)
}

func newTestGatewayOpt(t *testing.T, backendURL string, allow AllowFunc, cors CORSFunc) *httptest.Server {
	t.Helper()
	u, err := url.Parse(backendURL)
	if err != nil {
		t.Fatalf("parse backend URL: %v", err)
	}
	h := NewHandler(HandlerOptions{
		Dial:  func(t Target) (string, string) { return "http", u.Host },
		Allow: allow,
		CORS:  cors,
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestForwardingStripsPrefixAndPreservesRest(t *testing.T) {
	var gotPath, gotQuery, gotXFF, gotXFH, gotHost, gotMethod string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotXFF = r.Header.Get("X-Forwarded-For")
		gotXFH = r.Header.Get("X-Forwarded-Host")
		gotHost = r.Host
		gotMethod = r.Method
		_, _ = io.WriteString(w, "backend-ok")
	}))
	defer backend.Close()

	gw := newTestGateway(t, backend.URL, allowAll)

	resp, err := http.Post(gw.URL+"/ns1/svc-a/8080/api/users?x=1&y=2", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("request via gateway: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "backend-ok" {
		t.Fatalf("body = %q", string(body))
	}
	if gotPath != "/api/users" {
		t.Errorf("backend path = %q, want /api/users", gotPath)
	}
	if gotQuery != "x=1&y=2" {
		t.Errorf("backend query = %q, want x=1&y=2", gotQuery)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("backend method = %q", gotMethod)
	}
	if gotXFF == "" {
		t.Errorf("X-Forwarded-For not set")
	}
	if gotXFH == "" {
		t.Errorf("X-Forwarded-Host not set")
	}
	backendHost := strings.TrimPrefix(backend.URL, "http://")
	if gotHost != backendHost {
		t.Errorf("backend Host = %q, want %q", gotHost, backendHost)
	}
}

func TestForwardingRootWhenNoRest(t *testing.T) {
	var gotPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
	}))
	defer backend.Close()

	gw := newTestGateway(t, backend.URL, allowAll)

	resp, err := http.Get(gw.URL + "/ns1/svc-a/8080")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotPath != "/" {
		t.Fatalf("backend path = %q, want /", gotPath)
	}
}

func TestBadRequestPaths(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer backend.Close()

	gw := newTestGateway(t, backend.URL, allowAll)

	for _, path := range []string{"/", "/only-two", "/ns/svc", "/UPPER/svc/8080", "/ns/svc/abc", "/ns/svc/0"} {
		resp, err := http.Get(gw.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s: status = %d, want 400", path, resp.StatusCode)
		}
	}
}

func TestNamespaceNotAllowed(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("backend must not be reached")
	}))
	defer backend.Close()

	gw := newTestGateway(t, backend.URL, func(ns string) bool { return ns == "stg1" })

	resp, err := http.Get(gw.URL + "/prod/svc-a/8080/api")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestFailClosedWithoutAllowFunc(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer backend.Close()

	h := NewHandler(HandlerOptions{Dial: func(t Target) (string, string) { return "http", "backend" }})
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/ns/svc/8080/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (nil Allow must fail closed)", resp.StatusCode)
	}
}

func TestCORSPreflightAllowed(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("preflight must not reach backend")
	}))
	defer backend.Close()

	gw := newTestGatewayOpt(t, backend.URL, allowAll, corsAllow("https://a.example"))

	req, _ := http.NewRequest(http.MethodOptions, gw.URL+"/ns1/svc-a/8080/api/users", nil)
	req.Header.Set("Origin", "https://a.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "Content-Type")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://a.example" {
		t.Errorf("ACAO = %q, want https://a.example", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Methods"); got != http.MethodPost {
		t.Errorf("ACAM = %q, want POST", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Headers"); got != "Content-Type" {
		t.Errorf("ACAH = %q, want Content-Type", got)
	}
	if resp.Header.Get("Access-Control-Max-Age") == "" {
		t.Error("Access-Control-Max-Age missing")
	}
	if resp.Header.Get("Vary") != "Origin" {
		t.Errorf("Vary = %q, want Origin", resp.Header.Get("Vary"))
	}
}

func TestCORSPreflightDenied(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("denied preflight must not reach backend")
	}))
	defer backend.Close()

	gw := newTestGatewayOpt(t, backend.URL, allowAll, corsAllow("https://a.example"))

	req, _ := http.NewRequest(http.MethodOptions, gw.URL+"/ns1/svc-a/8080/api/users", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("denied preflight must not carry ACAO")
	}
}

func TestCORSActualRequestOverridesBackendHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://evil.example")
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()

	gw := newTestGatewayOpt(t, backend.URL, allowAll, corsAllow("https://a.example"))

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/ns1/svc-a/8080/api/users", nil)
	req.Header.Set("Origin", "https://a.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://a.example" {
		t.Errorf("ACAO = %q, want https://a.example (backend value must be overridden)", got)
	}
	if resp.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Error("ACAC missing for specific origin")
	}
	if vs := resp.Header.Values("Access-Control-Allow-Origin"); len(vs) != 1 {
		t.Errorf("duplicated ACAO: %v", vs)
	}
}

func TestCORSActualRequestWildcard(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://evil.example")
	}))
	defer backend.Close()

	gw := newTestGatewayOpt(t, backend.URL, allowAll, corsAllow("*"))

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/ns1/svc-a/8080/", nil)
	req.Header.Set("Origin", "https://whatever.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("ACAO = %q, want *", got)
	}
	if resp.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Error("wildcard must not carry credentials header")
	}
}

func TestCORSActualRequestDeniedStripsBackendHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://evil.example")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	gw := newTestGatewayOpt(t, backend.URL, allowAll, corsAllow("https://a.example"))

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/ns1/svc-a/8080/", nil)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (actual request still forwarded)", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("backend ACAO must be stripped, got %q", got)
	}
}

func TestCORSInactivePassthrough(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://backend.example")
		w.Header().Set("Access-Control-Expose-Headers", "X-Trace-Id")
	}))
	defer backend.Close()

	// CORS 未启用（nil）：后端自身的 CORS 头原样透传。
	gw := newTestGateway(t, backend.URL, allowAll)

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/ns1/svc-a/8080/", nil)
	req.Header.Set("Origin", "https://backend.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://backend.example" {
		t.Errorf("ACAO = %q, want passthrough of backend value", got)
	}
	if got := resp.Header.Get("Access-Control-Expose-Headers"); got != "X-Trace-Id" {
		t.Errorf("Expose-Headers = %q, want passthrough", got)
	}
}

func TestCORSPlainOptionsForwarded(t *testing.T) {
	var gotMethod string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
	}))
	defer backend.Close()

	// 不带 Access-Control-Request-Method 的 OPTIONS 不是预检，照常转发。
	gw := newTestGatewayOpt(t, backend.URL, allowAll, corsAllow("*"))

	req, _ := http.NewRequest(http.MethodOptions, gw.URL+"/ns1/svc-a/8080/", nil)
	req.Header.Set("Origin", "https://a.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if gotMethod != http.MethodOptions {
		t.Errorf("backend method = %q, want OPTIONS", gotMethod)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("ACAO = %q, want *", got)
	}
}

func TestErrorHandlerServiceNotFound(t *testing.T) {
	h := NewHandler(HandlerOptions{Allow: allowAll})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ns1/nope/8080/x", nil)

	h.errorHandler(rec, req, &net.DNSError{
		Err:        "no such host",
		Name:       "nope.ns1.svc.cluster.local",
		IsNotFound: true,
	})

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service not found") {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

func TestWebSocketUpgradeEcho(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\n"+
			"Upgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw) // 升级后 echo 往返
	}))
	defer backend.Close()

	gw := newTestGateway(t, backend.URL, allowAll)
	gwHost := strings.TrimPrefix(gw.URL, "http://")

	conn, err := net.Dial("tcp", gwHost)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := "GET /ns1/ws-svc/8080/chat HTTP/1.1\r\n" +
		"Host: " + gwHost + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatalf("write after upgrade: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(buf) != "hello" {
		t.Fatalf("echo = %q, want hello", string(buf))
	}
}
