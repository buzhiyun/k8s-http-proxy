package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRegistryOutput(t *testing.T) {
	r := NewRegistry()
	r.ObserveRequest("ns1", "svc-a", 8080, 200, 100*time.Millisecond)
	r.ObserveRequest("ns1", "svc-a", 8080, 200, 50*time.Millisecond)
	r.ObserveRequest("ns1", "svc-a", 8080, 502, 0)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, nil)
	out := rec.Body.String()

	for _, want := range []string{
		`k8s_http_proxy_requests_total{namespace="ns1",service="svc-a",port="8080",code="200"} 2`,
		`k8s_http_proxy_requests_total{namespace="ns1",service="svc-a",port="8080",code="502"} 1`,
		`k8s_http_proxy_request_duration_seconds_sum{namespace="ns1",service="svc-a",port="8080"} 0.15`,
		`k8s_http_proxy_uptime_seconds`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\noutput:\n%s", want, out)
		}
	}
}
