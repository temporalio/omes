package harness

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/metrics"
	sdkclient "go.temporal.io/sdk/client"
	"go.uber.org/zap"
)

type ClientConfig struct {
	TargetHost string
	Namespace  string
	APIKey     string
	TLS        *tls.Config
	Logger     *zap.SugaredLogger
	Metrics    *metrics.Metrics
}

type ClientFactory func(ClientConfig) (sdkclient.Client, error)

type clientConfigOptions struct {
	Logger                  *zap.SugaredLogger
	ServerAddress           string
	Namespace               string
	AuthHeader              string
	EnableTLS               bool
	TLSCertPath             string
	TLSKeyPath              string
	TLSCombinedPath         string
	TLSServerName           string
	DisableHostVerification bool
	PromListenAddress       string
}

// BuildSDKClientOptions converts the harness client config into Go SDK client
// options.
func BuildSDKClientOptions(config ClientConfig) sdkclient.Options {
	logger := config.Logger
	if logger == nil {
		nop := zap.NewNop()
		logger = nop.Sugar()
	}
	clientMetrics := config.Metrics
	if clientMetrics == nil {
		clientMetrics = &metrics.Metrics{
			Registry: prometheus.NewRegistry(),
			Cache:    make(map[string]any),
		}
	}
	options := sdkclient.Options{
		HostPort:       config.TargetHost,
		Namespace:      config.Namespace,
		Logger:         clioptions.NewZapAdapter(logger.Desugar()),
		MetricsHandler: clientMetrics.NewHandler(),
	}
	options.ConnectionOptions.TLS = config.TLS
	if config.APIKey != "" {
		options.Credentials = sdkclient.NewAPIKeyStaticCredentials(config.APIKey)
	}
	return options
}

func DefaultClientFactory(config ClientConfig) (sdkclient.Client, error) {
	options := BuildSDKClientOptions(config)
	client, err := sdkclient.Dial(options)
	if err != nil {
		return nil, fmt.Errorf("failed to dial: %w", err)
	}
	return client, nil
}

func buildClientConfig(opts clientConfigOptions) (ClientConfig, error) {
	logger := opts.Logger
	if logger == nil {
		nop := zap.NewNop()
		logger = nop.Sugar()
	}
	tlsConfig, err := buildTLSConfig(opts)
	if err != nil {
		return ClientConfig{}, err
	}
	clientMetrics, err := buildMetrics(logger, opts.PromListenAddress)
	if err != nil {
		return ClientConfig{}, err
	}
	return ClientConfig{
		TargetHost: opts.ServerAddress,
		Namespace:  opts.Namespace,
		APIKey:     buildAPIKey(opts.AuthHeader, tlsConfig != nil),
		TLS:        tlsConfig,
		Logger:     logger,
		Metrics:    clientMetrics,
	}, nil
}

func buildTLSConfig(opts clientConfigOptions) (*tls.Config, error) {
	tlsConfig := &tls.Config{
		InsecureSkipVerify: opts.DisableHostVerification,
		ServerName:         opts.TLSServerName,
	}
	if opts.TLSCombinedPath != "" {
		if opts.TLSCertPath != "" || opts.TLSKeyPath != "" {
			return nil, fmt.Errorf("Combined TLS PEM specified together with a cert or key path!")
		}
		pemBytes, err := os.ReadFile(opts.TLSCombinedPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read combined TLS PEM: %w", err)
		}
		cert, err := clioptions.X509KeyPairFromCombinedPEM(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to load certs: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		return tlsConfig, nil
	}
	if opts.TLSCertPath != "" {
		if opts.TLSKeyPath == "" {
			return nil, fmt.Errorf("Client cert specified, but not client key!")
		}
		cert, err := tls.LoadX509KeyPair(opts.TLSCertPath, opts.TLSKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load certs: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		return tlsConfig, nil
	}
	if opts.TLSKeyPath != "" {
		return nil, fmt.Errorf("Client key specified, but not client cert!")
	}
	if opts.EnableTLS {
		return tlsConfig, nil
	}
	return nil, nil
}

// buildAPIKey falls back to the env var when the flag is empty, like clioptions.Dial, but only with TLS: the SDK
// turns TLS on for any API key, so an exported env var would otherwise break runs against a plaintext server.
func buildAPIKey(authHeader string, tls bool) string {
	if authHeader == "" && tls {
		authHeader = os.Getenv(clioptions.AUTH_HEADER_ENV_VAR)
	}
	if authHeader == "" {
		return ""
	}
	return strings.TrimPrefix(authHeader, "Bearer ")
}

func buildMetrics(logger *zap.SugaredLogger, listenAddress string) (*metrics.Metrics, error) {
	registry := prometheus.NewRegistry()
	clientMetrics := &metrics.Metrics{
		Registry: registry,
		Cache:    make(map[string]any),
	}
	if listenAddress == "" {
		return clientMetrics, nil
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Prometheus HTTP listener on %s: %w", listenAddress, err)
	}
	server := &http.Server{
		Addr:    listener.Addr().String(),
		Handler: mux,
	}
	clientMetrics.Server = server
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			logger.Errorf("Prometheus HTTP server error: %v", err)
		}
	}()
	return clientMetrics, nil
}
