package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

const (
	typeEgressPolicy = "substrate_egress_policy"

	// policyName is the only name the server accepts: an actor has one policy.
	policyName = "default"

	// answerKey is where private state keeps an answer.
	answerKey = "answer"
)

var (
	_ resource.ResourceWithImportState = &egressPolicyResource{}
	_ resource.ResourceWithModifyPlan  = &egressPolicyResource{}
)

type egressPolicyResource struct{ withClient }

func newEgressPolicyResource() resource.Resource { return &egressPolicyResource{} }

type egressPolicyModel struct {
	Atespace  types.String   `tfsdk:"atespace"`
	Actor     types.String   `tfsdk:"actor"`
	RulesJSON types.String   `tfsdk:"rules_json"`
	UID       types.String   `tfsdk:"uid"`
	Timeouts  timeouts.Value `tfsdk:"timeouts"`
}

// ref is the actor, which also identifies its policy.
func (m egressPolicyModel) ref() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: m.Atespace.ValueString(), Name: m.Actor.ValueString()}
}

func (r *egressPolicyResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = typeEgressPolicy
}

func (r *egressPolicyResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	uid := uidAttribute()
	uid.PlanModifiers = nil // see ModifyPlan
	resp.Schema = schema.Schema{
		MarkdownDescription: "The egress policy of an actor: what the actor may reach. There is one per actor. Without one, or " +
			"without a rule that matches, traffic is denied.\n\n" +
			"The resource owns the whole policy. A rule that somebody added, removed or changed is found and undone by the next " +
			"run, also if the policy was deleted and written anew. The order of the rules does not matter.\n\n" +
			"~> A change applies to new requests. Connections that are already open through `tlsPassthrough` or as WebSockets " +
			"are not cut.\n\n" +
			"## Recommended when nobody watches the runs\n\n" +
			"Keep the policy in a **configuration and state of its own, without the actor**, and write `atespace` and `actor` " +
			"as plain names, as in the first example. When an error stops a run, everything planned with it stops as well: in a " +
			"shared configuration, a template change that is refused would also stop the repair of the policy.\n\n" +
			"If the actor does not exist yet, creating the policy fails and says so, and the next run succeeds. The server " +
			"deletes the policy together with its actor. If the actor is created again, it cannot reach anything until the next " +
			"run has created the policy again.\n\n" +
			"In a shared configuration, add `replace_triggered_by`, as in the second example. Otherwise the policy of a " +
			"replaced actor is only created by the run after that.",
		Attributes: map[string]schema.Attribute{
			"atespace": nameAttribute("Atespace of the actor."),
			"actor":    nameAttribute("Name of the actor."),
			"rules_json": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "List of [`EgressRule`](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/reference/api-guide.md), " +
					"written with `jsonencode()`. `[]` denies everything. Unknown fields are an error while planning.\n\n" +
					"If the policy has fields that this version of the provider does not know, the state shows them in an item " +
					"`@unknownFields`, and the next run removes them.",
				Validators:    []validator.String{jsonValidator{"a list of egress rules", func(s string) error { _, err := parseRules(s); return err }}},
				PlanModifiers: []planmodifier.String{sameJSON{same: sameRules}},
			},
			"uid":      uid,
			"timeouts": timeouts.AttributesAll(ctx),
		},
	}
}

// ModifyPlan plans an unknown uid for every update, because an update takes over
// a policy that was recreated by hand, but only if there is anything to update.
func (r *egressPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var uid types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("uid"), &uid)...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("uid"), uid)...)
	if !resp.Plan.Raw.Equal(req.State.Raw) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("uid"), types.StringUnknown())...)
	}
}

// get reads the policy once.
func (r *egressPolicyResource) get(ctx context.Context, actor *ateapi.ObjectRef) (*ateapi.EgressPolicy, error) {
	return r.client.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: actor, Name: policyName})
}

func (r *egressPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m egressPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Create(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ref()
	rules, err := parseRules(m.RulesJSON.ValueString())
	var p *ateapi.EgressPolicy
	if err == nil {
		p, err = r.client.CreateActorEgressPolicy(ctx, &ateapi.CreateActorEgressPolicyRequest{Actor: ref, EgressPolicy: &ateapi.EgressPolicy{
			Metadata: &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: policyName},
			Rules:    rules,
		}})
	}
	if client.Code(err) == codes.FailedPrecondition {
		err = fmt.Errorf("%s\n\nThe actor %s must exist before its policy. If something else creates it, the next run succeeds",
			client.Describe(err), refID(ref))
	}
	if err != nil {
		addError(&resp.Diagnostics, "create", typeEgressPolicy, refID(ref), err)
		return
	}
	m.UID = types.StringValue(p.GetMetadata().GetUid())
	private, err := newAnswer(m.RulesJSON.ValueString(), p)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode private state", err.Error())
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, answerKey, private)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *egressPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m egressPolicyModel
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

	live, err := client.Read(ctx, func(ctx context.Context) (*ateapi.EgressPolicy, error) { return r.get(ctx, m.ref()) })
	if client.Code(err) == codes.NotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	var rules string
	if err == nil {
		rules, err = writtenRules(m.RulesJSON.ValueString(), private, live)
	}
	if err != nil {
		addError(&resp.Diagnostics, "read", typeEgressPolicy, refID(m.ref()), err)
		return
	}
	// Another uid is not another object here: it is still this actor's only
	// policy, and must not escape the comparison.
	m.UID = types.StringValue(live.GetMetadata().GetUid())
	m.RulesJSON = types.StringValue(rules)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *egressPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m egressPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Update(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ref()
	rules, err := parseRules(m.RulesJSON.ValueString())
	var p *ateapi.EgressPolicy
	if err == nil {
		err = client.Retry(ctx, func(ctx context.Context) error {
			live, err := r.get(ctx, ref)
			if client.Code(err) == codes.NotFound {
				return errors.New("the policy, or its actor, was deleted after the plan was made. The next run creates it again")
			}
			if err != nil {
				return err
			}
			p, err = r.client.UpdateActorEgressPolicy(ctx, &ateapi.UpdateActorEgressPolicyRequest{Actor: ref, EgressPolicy: &ateapi.EgressPolicy{
				Metadata: &ateapi.ResourceMetadata{
					Atespace: ref.Atespace, Name: policyName, Uid: live.GetMetadata().GetUid(), Version: live.GetMetadata().GetVersion(),
				},
				Rules: rules,
			}})
			return err
		})
	}
	if err != nil {
		addError(&resp.Diagnostics, "update", typeEgressPolicy, refID(ref), err)
		return
	}
	m.UID = types.StringValue(p.GetMetadata().GetUid())
	private, err := newAnswer(m.RulesJSON.ValueString(), p)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode private state", err.Error())
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, answerKey, private)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *egressPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m egressPolicyModel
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
			_, err := r.client.DeleteActorEgressPolicy(ctx, &ateapi.DeleteActorEgressPolicyRequest{
				Actor: ref, Name: policyName, Options: &ateapi.DeleteOptions{Uid: uid},
			})
			return err
		})
	if err != nil {
		addError(&resp.Diagnostics, "delete", typeEgressPolicy, refID(ref), err)
	}
}

func (r *egressPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importParts(ctx, req, resp, "atespace", "actor")
}
