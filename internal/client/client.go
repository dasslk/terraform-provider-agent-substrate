// Package client connects to Agent Substrate's API server, ate-api-server.
package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
)

// previewHeader tells the server that the client accepts preview features.
const previewHeader = "ate-preview-allowed"

// The api Service is headless: DNS returns one address per replica, and the
// default policy would send every call to the first.
const serviceConfig = `{"loadBalancingConfig": [{"round_robin":{}}]}`

// Config is how to reach and authenticate to the server.
type Config struct {
	Endpoint   string // host:port
	ServerName string // empty: the endpoint's host
	CAFile     string
	TokenFile  string
	Preview    bool
	UserAgent  string
}

// Client is a connection to the Control service.
type Client struct {
	ateapi.ControlClient
	conn *grpc.ClientConn
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// New prepares a connection. It reads the CA file but does not dial: the first
// call does.
func New(cfg Config) (*Client, error) {
	host, port, err := net.SplitHostPort(cfg.Endpoint)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("endpoint %q is not of the form host:port", cfg.Endpoint)
	}
	if cfg.TokenFile == "" {
		return nil, errors.New("no token file")
	}
	pem, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("reading the CA file: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("CA file %q contains no PEM certificate", cfg.CAFile)
	}
	serverName := cfg.ServerName
	if serverName == "" {
		serverName = host
	}

	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    roots,
			ServerName: serverName,
		})),
		grpc.WithPerRPCCredentials(tokenFile(cfg.TokenFile)),
		grpc.WithDefaultServiceConfig(serviceConfig),
		grpc.WithUserAgent(cfg.UserAgent),
		// A synchronous suspend can be silent for minutes. The server accepts a
		// ping every 30 seconds.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: time.Minute}),
	}
	if cfg.Preview {
		opts = append(opts, grpc.WithChainUnaryInterceptor(sendPreviewHeader))
	}
	conn, err := grpc.NewClient("dns:///"+cfg.Endpoint, opts...)
	if err != nil {
		return nil, err
	}
	return &Client{ControlClient: ateapi.NewControlClient(conn), conn: conn}, nil
}

func sendPreviewHeader(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	return invoke(metadata.AppendToOutgoingContext(ctx, previewHeader, "true"), method, req, reply, cc, opts...)
}

// tokenFile is a file that holds a bearer token. It is read for every call,
// because Kubernetes replaces projected tokens while they are in use. gRPC asks
// for it only on a connection whose server it has verified.
type tokenFile string

func (f tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	b, err := os.ReadFile(string(f))
	if err != nil {
		return nil, fmt.Errorf("reading the token file: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return nil, fmt.Errorf("token file %q is empty", string(f))
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (tokenFile) RequireTransportSecurity() bool { return true }
