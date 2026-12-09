package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sdaberdaku/keda-trino-scaler/externalscaler"
)

// reply is what the fake Trino answers for one query: one column per entry of
// cols, one row per entry of rows, or a Trino error.
type reply struct {
	cols  []string // Trino types, e.g. "bigint" or "decimal"
	rows  [][]any
	err   string
	delay time.Duration
}

// one is a result of a single column and a single row.
func one(typ string, v any) reply { return reply{cols: []string{typ}, rows: [][]any{{v}}} }

type recorded struct {
	header     http.Header
	body       string
	user, pass string
}

type fake struct {
	*httptest.Server
	mu      sync.Mutex
	posts   []recorded
	replies map[string]reply
}

// queries counts the POST /v1/statement requests.
func (f *fake) queries() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

func columnJSON(typ string) map[string]any {
	sig := map[string]any{"rawType": typ, "arguments": []any{}}
	name := typ
	if typ == "decimal" {
		name = "decimal(10,2)"
		sig["arguments"] = []any{
			map[string]any{"kind": "LONG", "value": 10},
			map[string]any{"kind": "LONG", "value": 2},
		}
	}
	return map[string]any{"name": "_col0", "type": name, "typeSignature": sig}
}

// fakeTrino serves the client protocol the way a coordinator does: the POST
// returns a nextUri, and the GET on it delivers the columns and rows (or the
// error) with no further nextUri. answer is called once per POST with the
// 1-based request number and the query text.
func fakeTrino(t *testing.T, useTLS bool, answer func(n int, query string) reply) *fake {
	t.Helper()
	return fakeTrinoWith(t, useTLS, nil, answer)
}

// fakeTrinoWith is fakeTrino with a hook to change the unstarted server, for
// example to require client certificates.
func fakeTrinoWith(t *testing.T, useTLS bool, tweak func(*httptest.Server), answer func(n int, query string) reply) *fake {
	t.Helper()
	f := &fake{replies: map[string]reply{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/statement", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		user, pass, _ := r.BasicAuth()
		f.mu.Lock()
		f.posts = append(f.posts, recorded{r.Header.Clone(), string(body), user, pass})
		n := len(f.posts)
		f.mu.Unlock()
		rep := answer(n, string(body))
		id := fmt.Sprintf("q%d", n)
		f.mu.Lock()
		f.replies[id] = rep
		f.mu.Unlock()
		if rep.delay > 0 {
			select {
			case <-time.After(rep.delay):
			case <-r.Context().Done():
				return
			}
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id":      id,
			"nextUri": fmt.Sprintf("%s://%s/v1/statement/executing/%s/0", scheme, r.Host, id),
			"stats":   map[string]any{"state": "QUEUED"},
		})
	})
	mux.HandleFunc("GET /v1/statement/executing/{id}/0", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		rep := f.replies[r.PathValue("id")]
		f.mu.Unlock()
		out := map[string]any{"id": r.PathValue("id"), "stats": map[string]any{"state": "FINISHED"}}
		if rep.err != "" {
			out["stats"] = map[string]any{"state": "FAILED"}
			out["error"] = map[string]any{
				"message": rep.err, "errorCode": 4, "errorName": "PERMISSION_DENIED", "errorType": "USER_ERROR",
			}
		} else {
			cols := []any{}
			for _, c := range rep.cols {
				cols = append(cols, columnJSON(c))
			}
			out["columns"] = cols
			out["data"] = rep.rows
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("DELETE /v1/statement/executing/{id}/0", func(w http.ResponseWriter, r *http.Request) {})
	f.Server = httptest.NewUnstartedServer(mux)
	if tweak != nil {
		tweak(f.Server)
	}
	if useTLS {
		f.Server.StartTLS()
	} else {
		f.Server.Start()
	}
	t.Cleanup(f.Close)
	return f
}

func value(typ string, v any) func(int, string) reply {
	return func(int, string) reply { return one(typ, v) }
}

func newScaler(f *fake, cfg Config) *Scaler {
	if cfg.Username == "" {
		cfg.Username = "keda"
	}
	if cfg.AllowedHosts == nil {
		cfg.AllowedHosts = []string{"127.0.0.1"}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = f.Client()
	}
	return NewScaler(cfg)
}

// meta is the trigger metadata for f, with extra keys overriding or adding.
func meta(f *fake, extra ...string) map[string]string {
	m := map[string]string{"serverAddress": f.URL, "query": "SELECT 1", "targetQueryValue": "5", "scalerAddress": "ignored:9090"}
	for i := 0; i < len(extra); i += 2 {
		if extra[i+1] == "-" {
			delete(m, extra[i])
		} else {
			m[extra[i]] = extra[i+1]
		}
	}
	return m
}

func ref(m map[string]string) *externalscaler.ScaledObjectRef {
	return &externalscaler.ScaledObjectRef{Name: "so", Namespace: "ns", ScalerMetadata: m}
}

func getMetric(t *testing.T, s *Scaler, m map[string]string) (float64, error) {
	t.Helper()
	resp, err := s.GetMetrics(context.Background(), &externalscaler.GetMetricsRequest{ScaledObjectRef: ref(m), MetricName: "s0-trino"})
	if err != nil {
		return 0, err
	}
	if len(resp.MetricValues) != 1 || resp.MetricValues[0].MetricName != "s0-trino" {
		t.Fatalf("unexpected metric values: %v", resp.MetricValues)
	}
	return resp.MetricValues[0].MetricValueFloat, nil
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if got := status.Code(err); got != code {
		t.Fatalf("code = %v (err %v), want %v", got, err, code)
	}
}

func TestGetMetricSpec(t *testing.T) {
	f := fakeTrino(t, false, value("bigint", 1))
	s := newScaler(f, Config{})
	resp, err := s.GetMetricSpec(context.Background(), ref(meta(f, "targetQueryValue", "2.5")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.MetricSpecs) != 1 || resp.MetricSpecs[0].MetricName != "trino" || resp.MetricSpecs[0].TargetSizeFloat != 2.5 {
		t.Fatalf("specs = %v", resp.MetricSpecs)
	}
	if n := f.queries(); n != 0 {
		t.Fatalf("GetMetricSpec made %d Trino requests", n)
	}
}

func TestGetMetricsValueTypes(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		v    any
		want float64
	}{{"bigint", 7, 7}, {"double", 3.5, 3.5}, {"decimal", "12.25", 12.25}} {
		t.Run(tc.typ, func(t *testing.T) {
			f := fakeTrino(t, false, value(tc.typ, tc.v))
			got, err := getMetric(t, newScaler(f, Config{}), meta(f))
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestIsActive(t *testing.T) {
	for _, tc := range []struct {
		v          int
		activation string
		want       bool
	}{{3, "", true}, {3, "3", false}, {3, "2.9", true}, {0, "", false}} {
		t.Run(fmt.Sprintf("%d/%q", tc.v, tc.activation), func(t *testing.T) {
			f := fakeTrino(t, false, value("bigint", tc.v))
			m := meta(f)
			if tc.activation != "" {
				m["activationTargetQueryValue"] = tc.activation
			}
			resp, err := newScaler(f, Config{}).IsActive(context.Background(), ref(m))
			if err != nil || resp.Result != tc.want {
				t.Fatalf("got %v, %v; want %v", resp, err, tc.want)
			}
		})
	}
}

func TestRequestShape(t *testing.T) {
	f := fakeTrino(t, true, value("bigint", 1))
	s := newScaler(f, Config{Password: "s3cret"})
	// f.URL is https://127.0.0.1:port; the client trusts the test certificate.
	if _, err := getMetric(t, s, meta(f, "catalog", "memory", "schema", "default", "query", "SELECT count(*) FROM jobs")); err != nil {
		t.Fatal(err)
	}
	if f.queries() != 1 {
		t.Fatalf("queries = %d", f.queries())
	}
	r := f.posts[0]
	if r.user != "keda" || r.pass != "s3cret" {
		t.Errorf("basic auth = %q:%q", r.user, r.pass)
	}
	for k, want := range map[string]string{"X-Trino-Source": "keda-trino-scaler", "X-Trino-Catalog": "memory", "X-Trino-Schema": "default"} {
		if got := r.header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if r.body != "SELECT count(*) FROM jobs" {
		t.Errorf("body = %q", r.body)
	}
}

func TestCachePairCostsOneQuery(t *testing.T) {
	f := fakeTrino(t, false, value("bigint", 4))
	s := newScaler(f, Config{})
	m := meta(f)
	if _, err := getMetric(t, s, m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IsActive(context.Background(), ref(m)); err != nil {
		t.Fatal(err)
	}
	if n := f.queries(); n != 1 {
		t.Fatalf("pair cost %d queries, want 1", n)
	}
	if _, err := getMetric(t, s, meta(f, "query", "SELECT 2")); err != nil {
		t.Fatal(err)
	}
	if n := f.queries(); n != 2 {
		t.Fatalf("different query: %d queries, want 2", n)
	}
}

func TestCacheExpires(t *testing.T) {
	f := fakeTrino(t, false, value("bigint", 4))
	s := newScaler(f, Config{})
	s.ttl = 50 * time.Millisecond
	m := meta(f)
	if _, err := getMetric(t, s, m); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if _, err := getMetric(t, s, m); err != nil {
		t.Fatal(err)
	}
	if n := f.queries(); n != 2 {
		t.Fatalf("queries = %d, want 2", n)
	}
}

func TestCacheConcurrent(t *testing.T) {
	f := fakeTrino(t, false, func(int, string) reply {
		r := one("bigint", 9)
		r.delay = 50 * time.Millisecond
		return r
	})
	s := newScaler(f, Config{})
	m := meta(f)
	var wg sync.WaitGroup
	got := make([]float64, 20)
	errs := make([]error, 20)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = getMetric(t, s, m)
		}()
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] != 9 {
			t.Fatalf("call %d: %v, %v", i, got[i], errs[i])
		}
	}
	if n := f.queries(); n != 1 {
		t.Fatalf("queries = %d, want 1", n)
	}
}

func TestErrorsAreNotCached(t *testing.T) {
	f := fakeTrino(t, false, func(n int, _ string) reply {
		if n == 1 {
			return reply{err: "boom"}
		}
		return one("bigint", 6)
	})
	s := newScaler(f, Config{})
	m := meta(f)
	_, err := getMetric(t, s, m)
	wantCode(t, err, codes.Unavailable)
	got, err := getMetric(t, s, m)
	if err != nil || got != 6 {
		t.Fatalf("second call = %v, %v", got, err)
	}
}

func TestBadResults(t *testing.T) {
	for name, rep := range map[string]reply{
		"null":            one("bigint", nil),
		"no rows":         {cols: []string{"bigint"}},
		"two cols":        {cols: []string{"bigint", "bigint"}, rows: [][]any{{1, 2}}},
		"varchar":         one("varchar", "abc"),
		"numeric varchar": one("varchar", "12"),
		"nan":             one("double", "NaN"),
		"infinity":        one("double", "Infinity"),
	} {
		t.Run(name, func(t *testing.T) {
			f := fakeTrino(t, false, func(int, string) reply { return rep })
			_, err := getMetric(t, newScaler(f, Config{}), meta(f))
			wantCode(t, err, codes.Unavailable)
		})
	}
}

func TestTrinoErrorMessage(t *testing.T) {
	f := fakeTrino(t, false, func(int, string) reply { return reply{err: "Access Denied: Cannot select from table"} })
	_, err := getMetric(t, newScaler(f, Config{}), meta(f))
	wantCode(t, err, codes.Unavailable)
	if !strings.Contains(err.Error(), "Access Denied: Cannot select from table") {
		t.Fatalf("message lost: %v", err)
	}
}

func TestQueryTimeout(t *testing.T) {
	f := fakeTrino(t, false, func(int, string) reply {
		r := one("bigint", 1)
		r.delay = 500 * time.Millisecond
		return r
	})
	start := time.Now()
	_, err := getMetric(t, newScaler(f, Config{}), meta(f, "queryTimeout", "50ms"))
	wantCode(t, err, codes.Unavailable)
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("took %v", d)
	}
}

func TestMetadataValidation(t *testing.T) {
	f := fakeTrino(t, false, value("bigint", 1))
	s := newScaler(f, Config{})
	for name, m := range map[string]map[string]string{
		"no serverAddress": meta(f, "serverAddress", "-"),
		"no query":         meta(f, "query", "-"),
		"no target":        meta(f, "targetQueryValue", "-"),
		"target text":      meta(f, "targetQueryValue", "abc"),
		"target zero":      meta(f, "targetQueryValue", "0"),
		"target negative":  meta(f, "targetQueryValue", "-1"),
		"activation text":  meta(f, "activationTargetQueryValue", "x"),
		"timeout text":     meta(f, "queryTimeout", "abc"),
		"timeout zero":     meta(f, "queryTimeout", "0s"),
		"scheme ftp":       meta(f, "serverAddress", "ftp://127.0.0.1"),
		"userinfo":         meta(f, "serverAddress", "https://u:p@127.0.0.1"),
		"path":             meta(f, "serverAddress", "https://127.0.0.1/path"),
		"query string":     meta(f, "serverAddress", "https://127.0.0.1?x=1"),
	} {
		t.Run(name, func(t *testing.T) {
			// Every RPC validates the whole metadata.
			_, err := s.GetMetricSpec(context.Background(), ref(m))
			wantCode(t, err, codes.InvalidArgument)
			_, err = s.IsActive(context.Background(), ref(m))
			wantCode(t, err, codes.InvalidArgument)
			_, err = s.GetMetrics(context.Background(), &externalscaler.GetMetricsRequest{ScaledObjectRef: ref(m)})
			wantCode(t, err, codes.InvalidArgument)
		})
	}
	if f.queries() != 0 {
		t.Fatalf("invalid metadata reached Trino")
	}
}

func TestAllowlist(t *testing.T) {
	f := fakeTrino(t, true, value("bigint", 8))
	// Send every connection to the fake, whatever the host name, so the
	// allowed host can be a name that does not exist.
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, f.Listener.Addr().String())
		},
		TLSClientConfig: f.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
	}}
	client.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true // test certificate is for example.com
	s := NewScaler(Config{Username: "keda", AllowedHosts: []string{"trino.example.com"}, HTTPClient: client})

	got, err := getMetric(t, s, meta(f, "serverAddress", "https://TRINO.Example.com:8443"))
	if err != nil || got != 8 {
		t.Fatalf("allowed host: %v, %v", got, err)
	}
	if f.queries() != 1 {
		t.Fatalf("queries = %d", f.queries())
	}
	for _, addr := range []string{"https://trino.example.com.evil.net", "https://other"} {
		_, err := getMetric(t, s, meta(f, "serverAddress", addr))
		wantCode(t, err, codes.InvalidArgument)
	}
	if f.queries() != 1 {
		t.Fatalf("disallowed host reached the fake")
	}
}

func TestPasswordNeedsTLS(t *testing.T) {
	f := fakeTrino(t, false, value("bigint", 1))
	_, err := getMetric(t, newScaler(f, Config{Password: "s3cret"}), meta(f))
	wantCode(t, err, codes.InvalidArgument)
	if !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("message does not name HTTPS: %v", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("password in error: %v", err)
	}
	if f.queries() != 0 {
		t.Fatal("password sent over http")
	}
	if _, err := getMetric(t, newScaler(f, Config{}), meta(f)); err != nil {
		t.Fatalf("no password over http: %v", err)
	}
}

func TestRejectionIsLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	s := NewScaler(Config{Username: "keda", Password: "secret-password", AllowedHosts: []string{"trino.example.com"}, HTTPClient: http.DefaultClient})
	_, err := s.GetMetricSpec(context.Background(), ref(map[string]string{
		"serverAddress": "https://not-allowed.example.com", "query": "SELECT 1", "targetQueryValue": "5",
	}))
	wantCode(t, err, codes.InvalidArgument)
	out := buf.String()
	for _, want := range []string{"not-allowed.example.com", `"name":"so"`, `"namespace":"ns"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q does not contain %s", out, want)
		}
	}
	if strings.Contains(out, "secret-password") {
		t.Errorf("log leaks the password: %q", out)
	}
}

func TestNextURIOutsideAllowlistIsRefused(t *testing.T) {
	var other int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&other, 1)
	}))
	t.Cleanup(second.Close)
	_, port, _ := net.SplitHostPort(second.Listener.Addr().String())

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"id":      "q1",
			"nextUri": "http://localhost:" + port + "/v1/statement/executing/q1/0",
			"stats":   map[string]any{"state": "QUEUED"},
		})
	}))
	t.Cleanup(first.Close)

	s := NewScaler(Config{Username: "keda", AllowedHosts: []string{"127.0.0.1"}})
	_, err := getMetric(t, s, map[string]string{"serverAddress": first.URL, "query": "SELECT 1", "targetQueryValue": "5"})
	wantCode(t, err, codes.Unavailable)
	if !strings.Contains(err.Error(), "localhost") {
		t.Fatalf("error does not name the refused host: %v", err)
	}
	if n := atomic.LoadInt32(&other); n != 0 {
		t.Fatalf("the host outside the allowlist received %d requests", n)
	}
}

func TestTimeoutCancelsQueryOnServer(t *testing.T) {
	deleted := make(chan string, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			json.NewEncoder(w).Encode(map[string]any{
				"id":      "q1",
				"nextUri": srv.URL + "/v1/statement/executing/q1/0",
				"stats":   map[string]any{"state": "QUEUED"},
			})
		case http.MethodGet:
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
		case http.MethodDelete:
			select {
			case deleted <- r.URL.Path:
			default:
			}
		}
	}))
	t.Cleanup(srv.Close)

	s := NewScaler(Config{Username: "keda", AllowedHosts: []string{"127.0.0.1"}})
	_, err := getMetric(t, s, map[string]string{"serverAddress": srv.URL, "query": "SELECT 1", "targetQueryValue": "5", "queryTimeout": "100ms"})
	wantCode(t, err, codes.Unavailable)
	select {
	case path := <-deleted:
		if path != "/v1/statement/executing/q1/0" {
			t.Fatalf("DELETE for %q", path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no DELETE reached the server after the timeout")
	}
}
