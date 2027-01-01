// Package provider implements the OpenTofu / Terraform provider for Agent
// Substrate.
package provider

import (
	"context"
	"os"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

var _ provider.Provider = &substrateProvider{}

type substrateProvider struct {
	version string
}

// New returns a provider factory.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &substrateProvider{version: version}
	}
}

// Environment variables. An argument in the configuration wins over its
// variable.
const (
	envEndpoint   = "SUBSTRATE_ENDPOINT"
	envServerName = "SUBSTRATE_SERVER_NAME"
	envCAFile     = "SUBSTRATE_CA_FILE"
	envTokenFile  = "SUBSTRATE_TOKEN_FILE"
	envPreview    = "SUBSTRATE_PREVIEW"
)

type providerModel struct {
	Endpoint   types.String `tfsdk:"endpoint"`
	ServerName types.String `tfsdk:"server_name"`
	CAFile     types.String `tfsdk:"ca_file"`
	TokenFile  types.String `tfsdk:"token_file"`
	Preview    types.Bool   `tfsdk:"preview"`
}

// Metadata sets the resources' prefix. It is shorter than the provider's
// address, dasslk/agent-substrate; see DESIGN.md.
func (p *substrateProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "substrate"
	resp.Version = p.version
}

func (p *substrateProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manage [Agent Substrate](https://github.com/agent-substrate/substrate) atespaces and their access " +
			"policies, actor templates, actors and egress policies through its gRPC API.\n\n" +
			"The provider is made for unattended runs: what could lose an actor's data is an error unless the " +
			"configuration allows it.\n\n" +
			"Every argument can also be set with an environment variable; the configuration takes precedence. " +
			"The connection always uses TLS 1.3 or later, and the token is sent only to a server whose certificate " +
			"was verified. There is no option to turn that off.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Address of `ate-api-server` as `host:port`, for example `api.ate-system.svc:443`. " +
					"Required here or as `" + envEndpoint + "`.",
			},
			"server_name": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Name to verify in the server's certificate. Default: the endpoint's host. " +
					"Set it when the endpoint is another address, such as a port-forward. Environment variable `" + envServerName + "`.",
			},
			"ca_file": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "PEM file with the certificates that verify the server; the system's are not used. In the " +
					"cluster this is the trust bundle of the signer `servicedns.podcert.ate.dev/identity`. " +
					"Required here or as `" + envCAFile + "`.",
			},
			"token_file": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "File with the bearer token, for example a projected ServiceAccount token with the audience " +
					"`api.ate-system.svc`. It is read again for every call, so it may be rotated at any time. " +
					"Required here or as `" + envTokenFile + "`.",
			},
			"preview": schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Allow preview features, by sending `ate-preview-allowed: true`. The server must have them " +
					"enabled too. Default `false`. Environment variable `" + envPreview + "`.",
			},
		},
	}
}

func (p *substrateProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var m providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg := m.resolve(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg.UserAgent = "terraform-provider-agent-substrate/" + p.version
	c, err := client.New(cfg)
	if err != nil {
		resp.Diagnostics.AddError("Cannot set up the connection to Agent Substrate", err.Error())
		return
	}
	resp.ResourceData = c
}

// resolve applies the environment variables and reports what is missing.
func (m providerModel) resolve(diags *diag.Diagnostics) client.Config {
	str := func(v types.String, attr, env string, required bool) string {
		if v.IsUnknown() {
			diags.AddAttributeError(path.Root(attr), "Unknown provider argument",
				attr+" depends on a value that is known only after apply. Use a fixed value or "+env+".")
			return ""
		}
		s := v.ValueString()
		if s == "" {
			s = os.Getenv(env)
		}
		if s == "" && required {
			diags.AddAttributeError(path.Root(attr), "Missing provider argument", "Set "+attr+" or the environment variable "+env+".")
		}
		return s
	}
	cfg := client.Config{
		Endpoint:   str(m.Endpoint, "endpoint", envEndpoint, true),
		ServerName: str(m.ServerName, "server_name", envServerName, false),
		CAFile:     str(m.CAFile, "ca_file", envCAFile, true),
		TokenFile:  str(m.TokenFile, "token_file", envTokenFile, true),
		Preview:    m.Preview.ValueBool(),
	}
	if s := os.Getenv(envPreview); m.Preview.IsNull() && s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			diags.AddAttributeError(path.Root("preview"), "Invalid provider argument", envPreview+" must be true or false.")
		}
		cfg.Preview = b
	}
	if m.Preview.IsUnknown() {
		diags.AddAttributeError(path.Root("preview"), "Unknown provider argument", "preview depends on a value that is known only after apply.")
	}
	return cfg
}

func (p *substrateProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		newAtespaceResource,
		newActorTemplateResource,
		newActorResource,
		newEgressPolicyResource,
		newAtespaceAccessPolicyResource,
	}
}

func (p *substrateProvider) DataSources(context.Context) []func() datasource.DataSource { return nil }
