package provider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeAte is an in-process ate-api-server. It follows the rules of the real one
// at v1.1.0 (cmd/ateapi/internal), which cannot be imported: versions, uids,
// preconditions, immutability, defaults and states. Files fake*_test.go hold one
// resource each.
type fakeAte struct {
	ateapi.UnimplementedControlServer

	addr, caFile, tokenFile string

	mu sync.Mutex
	// token is the only one accepted.
	token string
	// calls are the methods called, without reads.
	calls                []string
	sawToken, sawPreview bool
	// fail holds errors to return, in order, before a method does anything.
	fail map[string][]error
	// before runs once, unlocked, before a method does anything.
	before map[string]func()

	// newDefaults imitates an upgraded server that fills in more fields.
	newDefaults bool
	// golden is how golden snapshots end: "" (well), "fail" or "stuck".
	golden string
	// suspendMode is the mode of the last SuspendActor.
	suspendMode ateapi.DurabilityMode

	atespaces map[string]*ateapi.Atespace
	templates map[string]*ateapi.ActorTemplate
	actors    map[string]*ateapi.Actor
	policies  map[string]*ateapi.EgressPolicy
	// accessPolicies are the atespaces' policies, by atespace.
	accessPolicies map[string]*ateapi.AccessPolicy
}

const fakeToken = "first-token"

func newFakeAte(t *testing.T) *fakeAte {
	t.Helper()
	f := &fakeAte{
		token:     fakeToken,
		fail:      map[string][]error{},
		before:    map[string]func(){},
		atespaces: map[string]*ateapi.Atespace{},
		templates: map[string]*ateapi.ActorTemplate{},
		actors:    map[string]*ateapi.Actor{},
		policies:  map[string]*ateapi.EgressPolicy{},

		accessPolicies: map[string]*ateapi.AccessPolicy{},
	}
	dir := t.TempDir()
	f.caFile, f.tokenFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	cert := newServerCert(t, f.caFile)
	writeFile(t, f.tokenFile, fakeToken+"\n")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = lis.Addr().String()
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}})),
		grpc.UnaryInterceptor(f.intercept))
	ateapi.RegisterControlServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return f
}

const fakeServerName = "api.ate-system.svc"

// newServerCert issues a certificate for fakeServerName and writes the CA that
// signed it to caFile.
func newServerCert(t *testing.T, caFile string) tls.Certificate {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	sign := func(tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, key *ecdsa.PrivateKey) *x509.Certificate {
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	caKey, key := newKey(), newKey()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	ca = sign(ca, ca, &caKey.PublicKey, caKey)
	leaf := sign(&x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{fakeServerName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca, &key.PublicKey, caKey)
	writeFile(t, caFile, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})))
	return tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// intercept does what the real server's interceptors do: authentication,
// rejecting unknown fields, preview gates. It also serializes the calls.
func (f *fakeAte) intercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	f.mu.Lock()
	hook := f.before[method]
	delete(f.before, method)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	md, _ := metadata.FromIncomingContext(ctx)
	f.sawToken = f.sawToken || len(md.Get("authorization")) > 0
	preview := slices.Equal(md.Get("ate-preview-allowed"), []string{"true"})
	f.sawPreview = f.sawPreview || preview
	if !slices.Equal(md.Get("authorization"), []string{"Bearer " + f.token}) {
		return nil, status.Error(codes.Unauthenticated, "invalid bearer token")
	}
	if !strings.HasPrefix(method, "Get") && !strings.HasPrefix(method, "List") {
		f.calls = append(f.calls, method)
	}
	if errs := f.fail[method]; len(errs) > 0 {
		f.fail[method] = errs[1:]
		return nil, errs[0]
	}
	msg, ok := req.(proto.Message)
	if !ok {
		return nil, status.Error(codes.Internal, "not a protobuf message")
	}
	if err := checkFields(msg.ProtoReflect(), "", strings.HasPrefix(method, "Update"), preview); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

// checkFields rejects fields the server does not know, except in the status of
// an update, and gated ones without the preview header.
func checkFields(m protoreflect.Message, at string, update, preview bool) error {
	if len(m.GetUnknown()) > 0 {
		return status.Errorf(codes.InvalidArgument, "%s: unknown fields", at)
	}
	var err error
	check := func(v protoreflect.Value, at string) {
		if err == nil {
			err = checkFields(v.Message(), at, update, preview)
		}
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		name := at + "." + string(fd.Name())
		if update && fd.Name() == "status" {
			return true
		}
		if ann, ok := proto.GetExtension(fd.Options(), ateapi.E_Field).(*ateapi.FieldAnnotation); ok && !preview &&
			ann.GetPreviewGate() != nil && !ann.GetPreviewGate().GetAllowWhenDisabled() {
			err = status.Errorf(codes.InvalidArgument, "%s: Forbidden: requires a preview gate", name)
			return false
		}
		switch {
		case fd.IsMap() || fd.Kind() != protoreflect.MessageKind:
		case fd.IsList():
			for i := range v.List().Len() {
				check(v.List().Get(i), fmt.Sprintf("%s[%d]", name, i))
			}
		default:
			check(v, name)
		}
		return err == nil
	})
	return err
}

// edit changes the fake's data behind the provider's back.
func (f *fakeAte) edit(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// takeCalls returns the writes since the last time.
func (f *fakeAte) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func (f *fakeAte) providerBlock() string {
	return fmt.Sprintf(`
provider "substrate" {
  endpoint    = %q
  server_name = %q
  ca_file     = %q
  token_file  = %q
}
`, f.addr, fakeServerName, f.caFile, f.tokenFile)
}

func stampCreate(m *ateapi.ResourceMetadata) {
	now := timestamppb.Now()
	m.Uid, m.Version, m.CreateTime, m.UpdateTime, m.DeleteTime = uuid.NewString(), 1, now, now, nil
}

// checkGuards compares preconditions; an empty one is skipped unless required.
func checkGuards(what string, have *ateapi.ResourceMetadata, uid string, version int64, required bool) error {
	if required && (uid == "" || version == 0) {
		return status.Errorf(codes.InvalidArgument, "%s: uid and version are required", what)
	}
	if uid != "" && uid != have.GetUid() {
		return status.Errorf(codes.Aborted, "%s does not have uid %s", what, uid)
	}
	if version != 0 && version != have.GetVersion() {
		return status.Error(codes.Aborted, "concurrent update conflict, please retry")
	}
	return nil
}

func clone[T proto.Message](m T) T { return proto.CloneOf(m) }

// Atespaces.

func (f *fakeAte) CreateAtespace(_ context.Context, req *ateapi.CreateAtespaceRequest) (*ateapi.Atespace, error) {
	a := clone(req.GetAtespace())
	name := a.GetMetadata().GetName()
	if f.atespaces[name] != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Atespace %s already exists", name)
	}
	stampCreate(a.Metadata)
	f.atespaces[name] = a
	return clone(a), nil
}

func (f *fakeAte) GetAtespace(_ context.Context, req *ateapi.GetAtespaceRequest) (*ateapi.Atespace, error) {
	a := f.atespaces[req.GetAtespace().GetName()]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "Atespace %s not found", req.GetAtespace().GetName())
	}
	return clone(a), nil
}

func (f *fakeAte) DeleteAtespace(_ context.Context, req *ateapi.DeleteAtespaceRequest) (*ateapi.Atespace, error) {
	name := req.GetAtespace().GetName()
	a := f.atespaces[name]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "Atespace %s not found", name)
	}
	if err := checkGuards("Atespace "+name, a.Metadata, req.GetOptions().GetUid(), req.GetOptions().GetVersion(), false); err != nil {
		return nil, err
	}
	for k := range f.templates {
		if strings.HasPrefix(k, name+"/") {
			return nil, status.Errorf(codes.FailedPrecondition, "Atespace %s is not empty", name)
		}
	}
	for k := range f.actors {
		if strings.HasPrefix(k, name+"/") {
			return nil, status.Errorf(codes.FailedPrecondition, "Atespace %s is not empty", name)
		}
	}
	delete(f.atespaces, name)
	delete(f.accessPolicies, name) // the server deletes it with the atespace
	return a, nil
}

// addAtespace creates one behind the provider's back.
func (f *fakeAte) addAtespace(name string) {
	f.edit(func() {
		m := &ateapi.ResourceMetadata{Name: name}
		stampCreate(m)
		f.atespaces[name] = &ateapi.Atespace{Metadata: m}
	})
}

func key(ref interface {
	GetAtespace() string
	GetName() string
}) string {
	return ref.GetAtespace() + "/" + ref.GetName()
}

func stampUpdate(m *ateapi.ResourceMetadata) {
	m.Version++
	m.UpdateTime = timestamppb.Now()
}
