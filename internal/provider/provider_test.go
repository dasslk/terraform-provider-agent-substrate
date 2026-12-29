package provider

import (
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

func TestMain(m *testing.M) {
	if os.Getenv("TEST_KIND") == "" { // a real server needs the real ones
		client.BaseDelay = time.Millisecond
		client.PollInterval = 5 * time.Millisecond
	}
	os.Exit(m.Run())
}

var testProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"substrate": providerserver.NewProtocol6WithError(New("test")()),
}

const atespaceConfig = `
resource "substrate_atespace" "a" {
  name = "team-a"
}
`

// unitTest runs steps against f, in parallel with other tests. They all use f's
// provider block.
func unitTest(t *testing.T, f *fakeAte, steps ...resource.TestStep) {
	t.Helper()
	t.Parallel()
	for i := range steps {
		if steps[i].Config != "" {
			steps[i].Config = f.providerBlock() + steps[i].Config
		}
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testProviderFactories, Steps: steps})
}

// match finds words in an error whose lines OpenTofu may have wrapped.
func match(words string) *regexp.Regexp {
	return regexp.MustCompile(`(?s)` + regexp.MustCompile(`\s+`).ReplaceAllString(regexp.QuoteMeta(words), `[\s│]+`))
}

// Every argument comes from its variable, and the preview header is sent.
func TestProvider_environment(t *testing.T) {
	f := newFakeAte(t)
	t.Setenv(envEndpoint, f.addr)
	t.Setenv(envServerName, fakeServerName)
	t.Setenv(envCAFile, f.caFile)
	t.Setenv(envTokenFile, f.tokenFile)
	t.Setenv(envPreview, "true")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps:                    []resource.TestStep{{Config: `provider "substrate" {}` + atespaceConfig}},
	})
	if !f.sawPreview {
		t.Error("the preview header was not sent")
	}
}

func TestProvider_configurationWins(t *testing.T) {
	f := newFakeAte(t)
	t.Setenv(envEndpoint, "127.0.0.1:1")
	t.Setenv(envTokenFile, "/nonexistent")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps:                    []resource.TestStep{{Config: f.providerBlock() + atespaceConfig}},
	})
	if f.sawPreview {
		t.Error("the preview header was sent without being asked for")
	}
}

func TestProvider_missingArguments(t *testing.T) {
	for _, env := range []string{envEndpoint, envCAFile, envTokenFile} {
		t.Setenv(env, "")
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{Config: `provider "substrate" {}` + atespaceConfig, ExpectError: regexp.MustCompile(`SUBSTRATE_CA_FILE`)},
		},
	})
}

// A server that the CA did not sign must not see the token.
func TestProvider_wrongCA(t *testing.T) {
	f := newFakeAte(t)
	newServerCert(t, f.caFile) // overwrites it with another CA
	unitTest(t, f, resource.TestStep{Config: atespaceConfig, ExpectError: match("certificate signed by unknown authority")})
	if f.sawToken {
		t.Error("the token was sent to a server that was not verified")
	}
}

func TestProvider_wrongServerName(t *testing.T) {
	f := newFakeAte(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{{
			Config: `provider "substrate" {
				endpoint = "` + f.addr + `"
				ca_file = "` + f.caFile + `"
				token_file = "` + f.tokenFile + `"
			}` + atespaceConfig,
			ExpectError: match("cannot validate certificate for 127.0.0.1"),
		}},
	})
	if f.sawToken {
		t.Error("the token was sent to a server that was not verified")
	}
}

// Kubernetes replaces the token while the provider runs.
func TestProvider_tokenRotated(t *testing.T) {
	f := newFakeAte(t)
	c, err := client.New(client.Config{Endpoint: f.addr, ServerName: fakeServerName, CAFile: f.caFile, TokenFile: f.tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	r := &atespaceResource{withClient{c}}
	get := func() codes.Code {
		_, err := r.get(t.Context(), "team-a")
		return client.Code(err)
	}
	if got := get(); got != codes.NotFound {
		t.Fatalf("first token: %v", got)
	}
	f.edit(func() { f.token = "second-token" })
	if got := get(); got != codes.Unauthenticated {
		t.Fatalf("expired token: %v", got)
	}
	writeFile(t, f.tokenFile, "second-token")
	if got := get(); got != codes.NotFound {
		t.Errorf("rotated token on the same connection: %v", got)
	}
}

// A short outage is no error; a lasting one is, and removes nothing.
func TestProvider_unavailable(t *testing.T) {
	f := newFakeAte(t)
	down := status.Error(codes.Unavailable, "down for maintenance")
	unitTest(t, f,
		resource.TestStep{Config: atespaceConfig},
		resource.TestStep{
			PreConfig: func() { f.edit(func() { f.fail["GetAtespace"] = []error{down, down} }) },
			Config:    atespaceConfig,
		},
		resource.TestStep{
			PreConfig:   func() { f.edit(func() { f.fail["GetAtespace"] = []error{down, down, down, down, down} }) },
			Config:      atespaceConfig,
			ExpectError: match("Unavailable: down for maintenance"),
		},
		resource.TestStep{
			PreConfig: func() {
				f.edit(func() { f.fail["GetAtespace"] = []error{status.Error(codes.PermissionDenied, "lacks can_get")} })
			},
			Config:      atespaceConfig,
			ExpectError: match("Cannot read substrate_atespace team-a"),
		},
		resource.TestStep{Config: atespaceConfig, PlanOnly: true},
	)
}

// check looks at the fake server after an apply.
func check(f func() error) resource.TestCheckFunc {
	return func(*terraform.State) error { return f() }
}
