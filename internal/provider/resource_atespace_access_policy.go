package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

const typeAtespaceAccessPolicy = "substrate_atespace_access_policy"

// The roles the server accepts on an atespace.
var atespaceRoles = []string{"owner", "editor", "viewer"}

var (
	_ resource.ResourceWithImportState = &atespaceAccessPolicyResource{}
	_ resource.ResourceWithModifyPlan  = &atespaceAccessPolicyResource{}

	// membersType is the type of the members of one role.
	membersType = types.SetType{ElemType: types.StringType}
)

type atespaceAccessPolicyResource struct{ withClient }

func newAtespaceAccessPolicyResource() resource.Resource { return &atespaceAccessPolicyResource{} }

type atespaceAccessPolicyModel struct {
	Atespace      types.String   `tfsdk:"atespace"`
	Bindings      types.Map      `tfsdk:"bindings"`
	UID           types.String   `tfsdk:"uid"`
	UnknownFields types.String   `tfsdk:"unknown_fields"`
	Timeouts      timeouts.Value `tfsdk:"timeouts"`
}

func (m atespaceAccessPolicyModel) ref() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Name: m.Atespace.ValueString()}
}

func (r *atespaceAccessPolicyResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = typeAtespaceAccessPolicy
}

func (r *atespaceAccessPolicyResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	uid := uidAttribute()
	uid.PlanModifiers = nil // see ModifyPlan
	resp.Schema = schema.Schema{
		MarkdownDescription: "The access policy of an atespace: which principals are `owner`, `editor` or `viewer` of it. " +
			"There is at most one per atespace. What each role allows is described in Substrate's " +
			"[authorization guide](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/authorization.md).\n\n" +
			"The resource owns the whole policy: a member that somebody added or removed by other means is found and undone " +
			"by the next run. It does not take over a policy that exists already; import it instead.\n\n" +
			"## Who has access after the policy is deleted\n\n" +
			"Destroying the resource, or changing `atespace`, deletes the policy. Every role it granted is gone from the next " +
			"call on.\n\n" +
			"| Who | Access to the atespace afterwards |\n" +
			"|---|---|\n" +
			"| Global owners, including the server's bootstrap owners | Everything |\n" +
			"| Global viewers | Read |\n" +
			"| A principal whose only role came from this policy | None: not to its objects, and not to using its templates or tags from another atespace |\n" +
			"| Substrate's own components | Unchanged |\n\n" +
			"Actors are not touched: running ones keep running, egress policies stay in force, and Substrate's router can " +
			"still resume them. Only a global owner can create the policy again.\n\n" +
			"~> **You can lock the provider out.** If its principal is an `owner` only through this policy, it may delete the " +
			"policy, or remove itself from it, but cannot undo that; a global owner has to. In that case, also add " +
			"`depends_on` with this resource to the actor templates and actors of the atespace. Otherwise a destroy may " +
			"delete the policy first, and then be denied the rest. The same applies if the provider's principal is an " +
			"`editor` only through this policy.\n\n" +
			"Deleting the atespace deletes its policy too.",
		Attributes: map[string]schema.Attribute{
			"atespace": nameAttribute("Name of the atespace."),
			"bindings": schema.MapAttribute{
				Required:    true,
				ElementType: membersType,
				MarkdownDescription: "Members of each role. The keys are `owner`, `editor` and `viewer`. A member is " +
					"`user:<id>`, where `<id>` is the principal as Substrate authenticates it, for example " +
					"`user:system:serviceaccount:<namespace>:<name>`. Write it as it is, not percent-encoded as in the server's " +
					"error messages. The server does not check that a principal exists: a misspelled one grants nothing. " +
					"Leave a role out if it has no members. `{}` is a policy that grants nothing. There can be at most 1500 " +
					"members in all.",
				Validators: []validator.Map{
					mapvalidator.NoNullValues(),
					mapvalidator.KeysAre(stringvalidator.OneOf(atespaceRoles...)),
					mapvalidator.ValueSetsAre(
						setvalidator.SizeAtLeast(1),
						setvalidator.NoNullValues(),
						setvalidator.ValueStringsAre(stringvalidator.UTF8LengthAtMost(512), memberValidator{}),
					),
				},
			},
			"uid": uid,
			"unknown_fields": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Normally empty. Holds, encoded, what a newer server keeps in the policy and this version " +
					"of the provider does not know, if it was not there after the last write. The next run removes it.",
			},
			"timeouts": timeouts.AttributesAll(ctx),
		},
	}
}

// memberValidator checks a member as the server does.
type memberValidator struct{}

func (memberValidator) Description(context.Context) string               { return `must be "user:<id>"` }
func (v memberValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (memberValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	id, ok := strings.CutPrefix(s, "user:")
	if !ok || strings.TrimSpace(id) == "" || id == "*" || strings.ContainsFunc(id, unicode.IsControl) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid member",
			fmt.Sprintf(`%q: a member must be "user:<id>", with an id that is not blank, not "*" and without control characters.`, s))
	}
}

// ModifyPlan plans that nothing unknown is left, so that unknown fields show as
// a difference.
func (r *atespaceAccessPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("unknown_fields"), "")...)
	planUIDOfPolicy(ctx, req, resp)
}

// get reads the policy once.
func (r *atespaceAccessPolicyResource) get(ctx context.Context, atespace *ateapi.ObjectRef) (*ateapi.AccessPolicy, error) {
	return r.client.GetAtespaceAccessPolicy(ctx, &ateapi.GetAtespaceAccessPolicyRequest{Atespace: atespace, Name: policyName})
}

func (r *atespaceAccessPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m atespaceAccessPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Create(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	bindings, diags := toBindings(ctx, m.Bindings)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ref()
	p, err := r.client.CreateAtespaceAccessPolicy(ctx, &ateapi.CreateAtespaceAccessPolicyRequest{
		Atespace: ref,
		AccessPolicy: &ateapi.AccessPolicy{
			Metadata: &ateapi.ResourceMetadata{Name: policyName},
			Bindings: bindings,
		},
	})
	if err != nil {
		addError(&resp.Diagnostics, "create", typeAtespaceAccessPolicy, ref.Name, err)
		return
	}
	m.UID = types.StringValue(p.GetMetadata().GetUid())
	m.UnknownFields = types.StringValue("")
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, answerKey, answeredUnknown(p))...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *atespaceAccessPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m atespaceAccessPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Read(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	private, diags := req.Private.GetKey(ctx, answerKey)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	live, err := client.Read(ctx, func(ctx context.Context) (*ateapi.AccessPolicy, error) { return r.get(ctx, m.ref()) })
	if client.Code(err) == codes.NotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	var unknown string
	if err == nil {
		unknown, err = newUnknown(private, live)
	}
	if err != nil {
		addError(&resp.Diagnostics, "read", typeAtespaceAccessPolicy, m.ref().Name, err)
		return
	}
	// As for egress policies, another uid is not another object: it is still
	// this atespace's only policy, and must not escape the comparison.
	m.UID = types.StringValue(live.GetMetadata().GetUid())
	m.UnknownFields = types.StringValue(unknown)
	m.Bindings, diags = fromBindings(ctx, live.GetBindings())
	resp.Diagnostics.Append(diags...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *atespaceAccessPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m atespaceAccessPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Update(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	bindings, diags := toBindings(ctx, m.Bindings)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ref()
	var p *ateapi.AccessPolicy
	err := client.Retry(ctx, func(ctx context.Context) error {
		live, err := r.get(ctx, ref)
		if client.Code(err) == codes.NotFound {
			return errors.New("the policy, or its atespace, was deleted after the plan was made. The next run creates it again")
		}
		if err != nil {
			return err
		}
		p, err = r.client.UpdateAtespaceAccessPolicy(ctx, &ateapi.UpdateAtespaceAccessPolicyRequest{
			Atespace: ref,
			AccessPolicy: &ateapi.AccessPolicy{
				Metadata: &ateapi.ResourceMetadata{
					Name: policyName, Uid: live.GetMetadata().GetUid(), Version: live.GetMetadata().GetVersion(),
				},
				Bindings: bindings,
			},
		})
		return err
	})
	if err != nil {
		addError(&resp.Diagnostics, "update", typeAtespaceAccessPolicy, ref.Name, err)
		return
	}
	m.UID = types.StringValue(p.GetMetadata().GetUid())
	m.UnknownFields = types.StringValue("")
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, answerKey, answeredUnknown(p))...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *atespaceAccessPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m atespaceAccessPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Delete(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref, uid := m.ref(), m.UID.ValueString()
	err := deleteByUID(ctx, uid,
		func(ctx context.Context) (string, error) {
			p, err := r.get(ctx, ref)
			return p.GetMetadata().GetUid(), err
		},
		func(ctx context.Context) error {
			_, err := r.client.DeleteAtespaceAccessPolicy(ctx, &ateapi.DeleteAtespaceAccessPolicyRequest{
				Atespace: ref, Name: policyName, Options: &ateapi.DeleteOptions{Uid: uid},
			})
			return err
		})
	if err != nil {
		addError(&resp.Diagnostics, "delete", typeAtespaceAccessPolicy, ref.Name, err)
	}
}

func (r *atespaceAccessPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importParts(ctx, req, resp, "atespace")
}

// toBindings is the request's form of the bindings, in a fixed order.
func toBindings(ctx context.Context, m types.Map) ([]*ateapi.Binding, diag.Diagnostics) {
	roles := map[string][]string{}
	diags := m.ElementsAs(ctx, &roles, false)
	var out []*ateapi.Binding
	for role, members := range roles {
		slices.Sort(members)
		out = append(out, &ateapi.Binding{Role: role, Members: members})
	}
	slices.SortFunc(out, func(a, b *ateapi.Binding) int { return strings.Compare(a.Role, b.Role) })
	return out, diags
}

// fromBindings is the state's form of the server's bindings.
func fromBindings(ctx context.Context, bindings []*ateapi.Binding) (types.Map, diag.Diagnostics) {
	roles := map[string][]string{}
	for _, b := range bindings {
		members := append(roles[b.GetRole()], b.GetMembers()...)
		if members == nil {
			members = []string{} // an empty set, not null
		}
		slices.Sort(members)
		roles[b.GetRole()] = slices.Compact(members)
	}
	return types.MapValueFrom(ctx, membersType, roles)
}

// unknownInPolicy is what this client has no name for in the policy, apart from
// its metadata.
func unknownInPolicy(p *ateapi.AccessPolicy) []byte {
	p = proto.CloneOf(p)
	p.Metadata = nil
	// The order of the bindings says nothing.
	slices.SortStableFunc(p.Bindings, func(a, b *ateapi.Binding) int { return strings.Compare(a.GetRole(), b.GetRole()) })
	return unknownFields(p.ProtoReflect())
}

// answeredUnknown is kept in private state after a write: what the server
// answered that this client does not know, such as a new default.
func answeredUnknown(p *ateapi.AccessPolicy) []byte {
	b, err := json.Marshal(unknownInPolicy(p))
	if err != nil {
		panic(err) // a byte slice always encodes
	}
	return b
}

// newUnknown is the unknown_fields of the live policy: empty if it holds no
// more than the answer to the last write did.
func newUnknown(private []byte, live *ateapi.AccessPolicy) (string, error) {
	var answered []byte
	if len(private) > 0 {
		if err := json.Unmarshal(private, &answered); err != nil {
			return "", fmt.Errorf("private state: %w", err)
		}
	}
	now := unknownInPolicy(live)
	if bytes.Equal(now, answered) {
		return "", nil
	}
	return base64.StdEncoding.EncodeToString(now), nil
}
