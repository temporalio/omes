package clioptions

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/pflag"
	"github.com/temporalio/omes/metrics"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

const AUTH_HEADER_ENV_VAR = "TEMPORAL_OMES_AUTH_HEADER"

type headersProvider map[string]string

func (hp headersProvider) GetHeaders(ctx context.Context) (map[string]string, error) {
	return hp, nil
}

func newHeadersProvider(headers map[string]string) headersProvider {
	return headers
}

// Options for creating a Temporal client.
type ClientOptions struct {
	// Address of Temporal server to connect to
	Address string
	// Temporal namespace
	Namespace string
	// Enable TLS
	EnableTLS bool
	// TLS client cert
	ClientCertPath string
	// TLS client private key
	ClientKeyPath string
	// TLS client key and certificate in one PEM file
	ClientCombinedPath string
	// TLS server name
	TLSServerName string
	// Authorization header value
	AuthHeader string
	// Disable Host Verification
	DisableHostVerification bool

	fs *pflag.FlagSet
}

// X509KeyPairFromCombinedPEM parses cert-manager's tls-combined.pem. X509KeyPair
// scans each argument for the block type it needs, so one blob serves as both.
func X509KeyPairFromCombinedPEM(pemBytes []byte) (tls.Certificate, error) {
	cert, err := tls.X509KeyPair(pemBytes, pemBytes)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("failed to parse combined PEM: %w", err)
	}
	return cert, nil
}

// loadTLSConfig inits a TLS config from the provided cert and key files.
func (c *ClientOptions) loadTLSConfig() (*tls.Config, error) {
	tlsConfig := &tls.Config{
		InsecureSkipVerify: c.DisableHostVerification,
		ServerName:         c.TLSServerName,
		MinVersion:         tls.VersionTLS13,
	}
	if c.ClientCombinedPath != "" {
		if c.ClientCertPath != "" || c.ClientKeyPath != "" {
			return nil, errors.New("got combined TLS PEM together with a cert or key path; use one or the other")
		}
		pemBytes, err := os.ReadFile(c.ClientCombinedPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read combined TLS PEM: %w", err)
		}
		cert, err := X509KeyPairFromCombinedPEM(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to load certs: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		return tlsConfig, nil
	}
	if c.ClientCertPath != "" {
		if c.ClientKeyPath == "" {
			return nil, errors.New("got TLS cert with no key")
		}
		cert, err := tls.LoadX509KeyPair(c.ClientCertPath, c.ClientKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load certs: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		return tlsConfig, nil
	} else if c.ClientKeyPath != "" {
		return nil, errors.New("got TLS key with no cert")
	}
	if c.EnableTLS {
		return tlsConfig, nil
	}
	return nil, nil
}

// MustDial connects to a Temporal server, with logging, metrics and loaded TLS certs.
func (c *ClientOptions) MustDial(metrics *metrics.Metrics, logger *zap.SugaredLogger) client.Client {
	client, err := c.Dial(metrics, logger)
	if err != nil {
		logger.Fatal(err)
	}
	return client
}

// Dial connects to a Temporal server, with logging, metrics, loaded TLS certs and set auth header.
func (c *ClientOptions) Dial(metrics *metrics.Metrics, logger *zap.SugaredLogger) (client.Client, error) {
	tlsCfg, err := c.loadTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load TLS config: %w", err)
	}
	var clientOptions client.Options
	clientOptions.HostPort = c.Address
	clientOptions.Namespace = c.Namespace
	clientOptions.ConnectionOptions.TLS = tlsCfg
	clientOptions.Logger = NewZapAdapter(logger.Desugar())
	clientOptions.MetricsHandler = metrics.NewHandler()

	if authHeader := c.authorizationHeader(); authHeader != "" {
		clientOptions.HeadersProvider = newHeadersProvider(map[string]string{
			"Authorization": authHeader,
		})
	}

	clientOptions.DataConverter = OmesDataConverter()

	client, err := client.Dial(clientOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to dial: %w", err)
	}
	logger.Infof("Client connected to %s, namespace: %s", c.Address, c.Namespace)
	return client, nil
}

// DialGRPC uses the same transport and authorization settings as the SDK client.
func (c *ClientOptions) DialGRPC() (*grpc.ClientConn, error) {
	tlsCfg, err := c.loadTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load TLS config: %w", err)
	}
	transport := insecure.NewCredentials()
	if tlsCfg != nil {
		transport = credentials.NewTLS(tlsCfg)
	}
	options := []grpc.DialOption{grpc.WithTransportCredentials(transport)}
	if authHeader := c.authorizationHeader(); authHeader != "" {
		options = append(options, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, response any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", authHeader)
			return invoke(ctx, method, req, response, conn, opts...)
		}))
	}
	return grpc.NewClient(c.Address, options...)
}

func (c *ClientOptions) authorizationHeader() string {
	if c.AuthHeader != "" {
		return c.AuthHeader
	}
	return os.Getenv(AUTH_HEADER_ENV_VAR)
}

func OmesDataConverter() converter.DataConverter {
	return converter.NewCompositeDataConverter(
		converter.NewNilPayloadConverter(),
		converter.NewByteSlicePayloadConverter(),
		&PassThroughPayloadConverter{},
		converter.NewProtoJSONPayloadConverter(),
		converter.NewProtoPayloadConverter(),
		converter.NewJSONPayloadConverter(),
	)
}

// FlagSet adds the relevant flags to populate the options struct and returns a pflag.FlagSet.
func (c *ClientOptions) FlagSet() *pflag.FlagSet {
	if c.fs != nil {
		return c.fs
	}

	c.fs = pflag.NewFlagSet("client_options", pflag.ExitOnError)
	c.fs.StringVar(&c.Address, "server-address", client.DefaultHostPort, "Address of Temporal server")
	c.fs.StringVar(&c.Namespace, "namespace", client.DefaultNamespace, "Namespace to connect to")
	c.fs.BoolVar(&c.EnableTLS, "tls", false, "Enable TLS")
	c.fs.StringVar(&c.ClientCertPath, "tls-cert-path", "", "Path to client TLS certificate")
	c.fs.StringVar(&c.ClientKeyPath, "tls-key-path", "", "Path to client private key")
	c.fs.StringVar(&c.ClientCombinedPath, "tls-combined-path", "",
		"Path to one PEM file holding both the client private key and certificate (cert-manager's tls-combined.pem). Mutually exclusive with --tls-cert-path and --tls-key-path")
	c.fs.BoolVar(&c.DisableHostVerification, "disable-tls-host-verification", false, "Disable TLS host verification")
	c.fs.StringVar(&c.TLSServerName, "tls-server-name", "", "TLS target server name")
	c.fs.StringVar(&c.AuthHeader, "auth-header", "",
		fmt.Sprintf("Authorization header value (can also be set via %s env var)", AUTH_HEADER_ENV_VAR))
	return c.fs
}

type PassThroughPayloadConverter struct{}

func (p *PassThroughPayloadConverter) ToPayload(value any) (*common.Payload, error) {
	if valuePayload, ok := value.(*common.Payload); ok {
		asBytes, err := proto.Marshal(valuePayload)
		if err != nil {
			return nil, fmt.Errorf("unable to encode raw payload: %w", err)
		}

		return &common.Payload{
			Metadata: map[string][]byte{
				"encoding": []byte(p.Encoding()),
			},
			Data: asBytes,
		}, nil
	}
	return nil, nil
}

func (p *PassThroughPayloadConverter) FromPayload(payload *common.Payload, valuePtr any) error {
	innerPayload := &common.Payload{}
	err := proto.Unmarshal(payload.GetData(), innerPayload)
	if err != nil {
		return fmt.Errorf("unable to decode raw payload: %w", err)
	}
	switch target := valuePtr.(type) {
	case *common.Payload:
		// The caller wants the encoded Payload itself, not its decoded value.
		proto.Reset(target)
		proto.Merge(target, innerPayload)
		return nil
	default:
		return converter.GetDefaultDataConverter().FromPayload(innerPayload, target)
	}
}

func (p *PassThroughPayloadConverter) ToString(payload *common.Payload) string {
	return base64.RawStdEncoding.EncodeToString(payload.GetData())
}

func (p *PassThroughPayloadConverter) Encoding() string {
	return "_passthrough"
}
