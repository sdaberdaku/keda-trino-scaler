package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/trinodb/trino-go-client/trino"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sdaberdaku/keda-trino-scaler/externalscaler"
)

const (
	metricName          = "trino"
	cacheTTL            = 2 * time.Second
	defaultQueryTimeout = 30 * time.Second
	source              = "keda-trino-scaler"
)

// Config is the process-level configuration of a Scaler.
type Config struct {
	Username     string
	Password     string
	AllowedHosts []string     // hostnames, compared case-insensitively
	HTTPClient   *http.Client // nil = the Trino client's default; tests inject a TLS test client
}

// Scaler is a KEDA external scaler that returns the single number a Trino
// query produces.
type Scaler struct {
	externalscaler.UnimplementedExternalScalerServer
	cfg     Config
	allowed map[string]bool
	client  *http.Client // cfg.HTTPClient with every request checked against allowed
	ttl     time.Duration

	mu    sync.Mutex
	cache map[cacheKey]*cacheEntry // never pruned: one entry per distinct trigger; add eviction if triggers churn
}

type cacheKey struct{ server, catalog, schema, query string }

// cacheEntry has its own lock, so a slow query blocks only callers of the same key.
type cacheEntry struct {
	mu    sync.Mutex
	value float64
	at    time.Time // when the query finished; zero = nothing cached
}

func NewScaler(cfg Config) *Scaler {
	allowed := map[string]bool{}
	for _, h := range cfg.AllowedHosts {
		allowed[strings.ToLower(strings.TrimSpace(h))] = true
	}
	base := http.DefaultTransport
	client := &http.Client{}
	if cfg.HTTPClient != nil {
		c := *cfg.HTTPClient // a copy: the caller's client is left alone
		client = &c
		if c.Transport != nil {
			base = c.Transport
		}
	}
	client.Transport = allowlistTransport{base: base, allowed: allowed}
	return &Scaler{cfg: cfg, allowed: allowed, client: client, ttl: cacheTTL, cache: map[cacheKey]*cacheEntry{}}
}

// allowlistTransport refuses any request whose host is not allowed. The Trino
// client follows the nextUri a server returns, so serverAddress alone does not
// bound where the credentials go.
type allowlistTransport struct {
	base    http.RoundTripper
	allowed map[string]bool
}

func (t allowlistTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := strings.ToLower(r.URL.Hostname()); !t.allowed[h] {
		return nil, fmt.Errorf("request to host %q refused: not in the allowed hosts", h)
	}
	return t.base.RoundTrip(r)
}

// params is the validated trigger metadata.
type params struct {
	server                 *url.URL
	query, catalog, schema string
	target, activation     float64
	timeout                time.Duration
}

func invalid(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

func parseFloat(md map[string]string, key string) (float64, bool, error) {
	raw, ok := md[key]
	if !ok {
		return 0, false, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, true, invalid("%s %q is not a number", key, raw)
	}
	return v, true, nil
}

// parse validates the whole trigger metadata; keys it does not know (KEDA adds
// some of its own) are ignored.
func (s *Scaler) parse(md map[string]string) (*params, error) {
	p := &params{query: md["query"], catalog: md["catalog"], schema: md["schema"], timeout: defaultQueryTimeout}
	if strings.TrimSpace(p.query) == "" {
		return nil, invalid("metadata query is required")
	}
	if md["serverAddress"] == "" {
		return nil, invalid("metadata serverAddress is required")
	}
	u, err := url.Parse(md["serverAddress"])
	switch {
	case err != nil:
		return nil, invalid("serverAddress is not a valid URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, invalid("serverAddress scheme must be http or https, got %q", u.Scheme)
	case u.Hostname() == "":
		return nil, invalid("serverAddress has no host")
	case u.User != nil:
		return nil, invalid("serverAddress must not contain user info")
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, invalid("serverAddress must be http(s)://host[:port] with no path, query or fragment")
	}
	if !s.allowed[strings.ToLower(u.Hostname())] {
		return nil, invalid("host %q is not in the allowed hosts", u.Hostname())
	}
	if s.cfg.Password != "" && u.Scheme != "https" {
		return nil, invalid("a Trino password is configured, so serverAddress must use HTTPS")
	}
	p.server = &url.URL{Scheme: u.Scheme, Host: u.Host}

	var ok bool
	if p.target, ok, err = parseFloat(md, "targetQueryValue"); err != nil {
		return nil, err
	} else if !ok {
		return nil, invalid("metadata targetQueryValue is required")
	} else if p.target <= 0 {
		return nil, invalid("targetQueryValue must be greater than 0")
	}
	if p.activation, _, err = parseFloat(md, "activationTargetQueryValue"); err != nil {
		return nil, err
	}
	if raw, ok := md["queryTimeout"]; ok {
		if p.timeout, err = time.ParseDuration(raw); err != nil || p.timeout <= 0 {
			return nil, invalid("queryTimeout %q must be a positive duration such as 30s", raw)
		}
	}
	return p, nil
}

// value returns the cached result of p's query or runs it.
func (s *Scaler) value(ctx context.Context, p *params) (float64, error) {
	key := cacheKey{p.server.String(), p.catalog, p.schema, p.query}
	s.mu.Lock()
	e := s.cache[key]
	if e == nil {
		e = &cacheEntry{}
		s.cache[key] = e
	}
	s.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.at.IsZero() && time.Since(e.at) < s.ttl {
		return e.value, nil
	}
	start := time.Now()
	v, err := s.runQuery(ctx, p)
	if err != nil {
		slog.Warn("trino query failed", "host", p.server.Host, "duration", time.Since(start), "error", err)
		return 0, status.Errorf(codes.Unavailable, "trino query failed: %v", err)
	}
	slog.Info("trino query", "host", p.server.Host, "duration", time.Since(start), "value", v)
	e.value, e.at = v, time.Now()
	return v, nil
}

// runQuery opens a connection for one query and closes it; the HTTP client
// pools the sockets.
func (s *Scaler) runQuery(ctx context.Context, p *params) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	server := *p.server
	if s.cfg.Password != "" {
		server.User = url.UserPassword(s.cfg.Username, s.cfg.Password)
	} else {
		server.User = url.User(s.cfg.Username)
	}
	connector, err := trino.NewConnector(&trino.Config{
		ServerURI:  server.String(),
		Source:     source,
		Catalog:    p.catalog,
		Schema:     p.schema,
		HTTPClient: s.client,
	})
	if err != nil {
		return 0, err
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	rows, err := db.QueryContext(ctx, p.query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return 0, err
	}
	if len(types) != 1 {
		return 0, fmt.Errorf("query returned %d columns, want 1", len(types))
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, errors.New("query returned no rows")
	}
	var raw any
	if err := rows.Scan(&raw); err != nil {
		return 0, err
	}
	return toFloat(raw, types[0].DatabaseTypeName())
}

// toFloat accepts the numeric Trino types; decimals arrive as strings, any
// other string is not a number even if it parses.
func toFloat(raw any, typ string) (float64, error) {
	var v float64
	switch x := raw.(type) {
	case nil:
		return 0, errors.New("query returned NULL")
	case int8:
		v = float64(x)
	case int16:
		v = float64(x)
	case int32:
		v = float64(x)
	case int64:
		v = float64(x)
	case float32:
		v = float64(x)
	case float64:
		v = x
	case string:
		if !strings.HasPrefix(strings.ToUpper(typ), "DECIMAL") {
			return 0, fmt.Errorf("query returned a %s, want a number", typ)
		}
		var err error
		if v, err = strconv.ParseFloat(x, 64); err != nil {
			return 0, fmt.Errorf("query returned an unreadable decimal %q", x)
		}
	default:
		return 0, fmt.Errorf("query returned a %s (%T), want a number", typ, raw)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("query returned %v", v)
	}
	return v, nil
}

// parseRef validates the metadata of ref and logs a rejection, so every RPC reports it in one place.
// The message is the gRPC error text; it never contains credentials.
func (s *Scaler) parseRef(ref *externalscaler.ScaledObjectRef) (*params, error) {
	p, err := s.parse(ref.GetScalerMetadata())
	if status.Code(err) == codes.InvalidArgument {
		slog.Warn("trigger rejected", "name", ref.GetName(), "namespace", ref.GetNamespace(), "reason", status.Convert(err).Message())
	}
	return p, err
}

func (s *Scaler) query(ctx context.Context, ref *externalscaler.ScaledObjectRef) (*params, float64, error) {
	p, err := s.parseRef(ref)
	if err != nil {
		return nil, 0, err
	}
	v, err := s.value(ctx, p)
	return p, v, err
}

func (s *Scaler) IsActive(ctx context.Context, ref *externalscaler.ScaledObjectRef) (*externalscaler.IsActiveResponse, error) {
	p, v, err := s.query(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &externalscaler.IsActiveResponse{Result: v > p.activation}, nil
}

func (s *Scaler) GetMetricSpec(_ context.Context, ref *externalscaler.ScaledObjectRef) (*externalscaler.GetMetricSpecResponse, error) {
	p, err := s.parseRef(ref)
	if err != nil {
		return nil, err
	}
	return &externalscaler.GetMetricSpecResponse{MetricSpecs: []*externalscaler.MetricSpec{
		{MetricName: metricName, TargetSizeFloat: p.target},
	}}, nil
}

func (s *Scaler) GetMetrics(ctx context.Context, req *externalscaler.GetMetricsRequest) (*externalscaler.GetMetricsResponse, error) {
	_, v, err := s.query(ctx, req.GetScaledObjectRef())
	if err != nil {
		return nil, err
	}
	return &externalscaler.GetMetricsResponse{MetricValues: []*externalscaler.MetricValue{
		{MetricName: req.GetMetricName(), MetricValueFloat: v},
	}}, nil
}
