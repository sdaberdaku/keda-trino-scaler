package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/sdaberdaku/keda-trino-scaler/externalscaler"
)

const defaultListen = ":9090"

// loadConfig reads the process configuration from the environment.
func loadConfig(getenv func(string) string) (cfg Config, listen string, err error) {
	cfg = Config{Username: getenv("TRINO_USERNAME"), Password: getenv("TRINO_PASSWORD")}
	if cfg.Username == "" {
		return cfg, "", errors.New("TRINO_USERNAME is required")
	}
	for _, h := range strings.Split(getenv("TRINO_ALLOWED_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			cfg.AllowedHosts = append(cfg.AllowedHosts, h)
		}
	}
	if len(cfg.AllowedHosts) == 0 {
		return cfg, "", errors.New("TRINO_ALLOWED_HOSTS is required (comma-separated Trino hostnames)")
	}
	if listen = getenv("LISTEN_ADDRESS"); listen == "" {
		listen = defaultListen
	}
	return cfg, listen, nil
}

// newServer serves the scaler and the gRPC health service (overall status SERVING).
func newServer(s *Scaler) *grpc.Server {
	srv := grpc.NewServer()
	externalscaler.RegisterExternalScalerServer(srv, s)
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer()) // a new health server starts SERVING
	return srv
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	cfg, listen, err := loadConfig(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "keda-trino-scaler:", err)
		os.Exit(1)
	}
	lis, err := net.Listen("tcp", listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "keda-trino-scaler:", err)
		os.Exit(1)
	}
	srv := newServer(NewScaler(cfg))

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-stop
		slog.Info("stopping", "signal", sig.String())
		srv.GracefulStop()
	}()

	slog.Info("listening", "address", lis.Addr().String(), "allowedHosts", cfg.AllowedHosts)
	if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		slog.Error("serve failed", "error", err)
		os.Exit(1)
	}
}
