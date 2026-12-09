package main

import (
	"context"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/sdaberdaku/keda-trino-scaler/externalscaler"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadConfig(t *testing.T) {
	cfg, listen, err := loadConfig(env(map[string]string{
		"TRINO_USERNAME":      "keda",
		"TRINO_PASSWORD":      "secret",
		"TRINO_ALLOWED_HOSTS": " A.example.com, b.example.com ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Username != "keda" || cfg.Password != "secret" {
		t.Fatalf("credentials = %q/%q", cfg.Username, cfg.Password)
	}
	if want := []string{"a.example.com", "b.example.com"}; !reflect.DeepEqual(cfg.AllowedHosts, want) {
		t.Fatalf("hosts = %q, want %q", cfg.AllowedHosts, want)
	}
	if listen != ":9090" {
		t.Fatalf("default listen = %q", listen)
	}

	_, listen, err = loadConfig(env(map[string]string{
		"TRINO_USERNAME": "keda", "TRINO_ALLOWED_HOSTS": "a.example.com", "LISTEN_ADDRESS": "127.0.0.1:1234",
	}))
	if err != nil || listen != "127.0.0.1:1234" {
		t.Fatalf("listen = %q, err %v", listen, err)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no username":     {map[string]string{"TRINO_ALLOWED_HOSTS": "a.example.com"}, "TRINO_USERNAME"},
		"no hosts":        {map[string]string{"TRINO_USERNAME": "keda"}, "TRINO_ALLOWED_HOSTS"},
		"only separators": {map[string]string{"TRINO_USERNAME": "keda", "TRINO_ALLOWED_HOSTS": " , ,"}, "TRINO_ALLOWED_HOSTS"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := loadConfig(env(tc.env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %s", err, tc.want)
			}
		})
	}
}

func TestServer(t *testing.T) {
	srv := newServer(NewScaler(Config{Username: "keda", AllowedHosts: []string{"127.0.0.1"}}))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); srv.Serve(lis) }()
	t.Cleanup(func() { srv.GracefulStop(); <-done })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	h, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil || h.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("health = %v, err %v", h, err)
	}

	c := externalscaler.NewExternalScalerClient(conn)
	m := map[string]string{"serverAddress": "http://127.0.0.1:8080", "query": "SELECT 1", "targetQueryValue": "5"}
	spec, err := c.GetMetricSpec(ctx, &externalscaler.ScaledObjectRef{Name: "so", Namespace: "ns", ScalerMetadata: m})
	if err != nil || len(spec.MetricSpecs) != 1 || spec.MetricSpecs[0].MetricName != "trino" {
		t.Fatalf("spec = %v, err %v", spec, err)
	}

	stream, err := c.StreamIsActive(ctx, &externalscaler.ScaledObjectRef{Name: "so", Namespace: "ns", ScalerMetadata: m})
	if err == nil {
		_, err = stream.Recv()
	}
	wantCode(t, err, codes.Unimplemented)
}
