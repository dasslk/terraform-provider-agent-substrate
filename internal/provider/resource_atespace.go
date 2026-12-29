package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

const typeAtespace = "substrate_atespace"

var _ resource.ResourceWithImportState = &atespaceResource{}

type atespaceResource struct{ withClient }

func newAtespaceResource() resource.Resource { return &atespaceResource{} }

type atespaceModel struct {
	Name     types.String   `tfsdk:"name"`
	UID      types.String   `tfsdk:"uid"`
	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

func (r *atespaceResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = typeAtespace
}

func (r *atespaceResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An atespace, the isolation boundary that actors and actor templates live in.\n\n" +
			"An atespace can only be deleted while it is empty. The server refuses otherwise, also because of actors, " +
			"templates, tags or external volumes that were created outside OpenTofu.",
		Attributes: map[string]schema.Attribute{
			"name":     nameAttribute("Name of the atespace."),
			"uid":      uidAttribute(),
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Create: true, Read: true, Delete: true}),
		},
	}
}

func (r *atespaceResource) get(ctx context.Context, name string) (*ateapi.Atespace, error) {
	return r.client.GetAtespace(ctx, &ateapi.GetAtespaceRequest{Atespace: &ateapi.ObjectRef{Name: name}})
}

func (r *atespaceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m atespaceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Create(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	created, err := r.client.CreateAtespace(ctx, &ateapi.CreateAtespaceRequest{
		Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: m.Name.ValueString()}},
	})
	if err != nil {
		addError(&resp.Diagnostics, "create", typeAtespace, m.Name.ValueString(), err)
		return
	}
	m.UID = types.StringValue(created.GetMetadata().GetUid())
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *atespaceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m atespaceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Read(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	live, err := client.Read(ctx, func(ctx context.Context) (*ateapi.Atespace, error) { return r.get(ctx, m.Name.ValueString()) })
	if client.Code(err) == codes.NotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		addError(&resp.Diagnostics, "read", typeAtespace, m.Name.ValueString(), err)
		return
	}
	uid := live.GetMetadata().GetUid()
	if !m.UID.IsNull() && m.UID.ValueString() != uid {
		resp.State.RemoveResource(ctx) // another object under the same name
		return
	}
	m.UID = types.StringValue(uid)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// Update only stores new timeouts: an atespace has nothing to change.
func (r *atespaceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m atespaceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
	}
}

func (r *atespaceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m atespaceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Delete(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	name, uid := m.Name.ValueString(), m.UID.ValueString()
	err := deleteByUID(ctx, uid,
		func(ctx context.Context) (string, error) {
			live, err := r.get(ctx, name)
			return live.GetMetadata().GetUid(), err
		},
		func(ctx context.Context) error {
			_, err := r.client.DeleteAtespace(ctx, &ateapi.DeleteAtespaceRequest{
				Atespace: &ateapi.ObjectRef{Name: name}, Options: &ateapi.DeleteOptions{Uid: uid},
			})
			return err
		})
	if err != nil {
		addError(&resp.Diagnostics, "delete", typeAtespace, name, err)
	}
}

func (r *atespaceResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importParts(ctx, req, resp, "name")
}
