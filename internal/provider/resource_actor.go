package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

const typeActor = "substrate_actor"

var (
	_ resource.ResourceWithImportState = &actorResource{}
	_ resource.ResourceWithModifyPlan  = &actorResource{}
)

type actorResource struct{ withClient }

func newActorResource() resource.Resource { return &actorResource{} }

type actorModel struct {
	Atespace              types.String   `tfsdk:"atespace"`
	Name                  types.String   `tfsdk:"name"`
	Template              types.String   `tfsdk:"template"`
	TemplateAtespace      types.String   `tfsdk:"template_atespace"`
	WorkerSelector        types.Map      `tfsdk:"worker_selector"`
	AllowTemplateChangeTo types.String   `tfsdk:"allow_template_change_to"`
	DeletionProtection    types.Bool     `tfsdk:"deletion_protection"`
	UID                   types.String   `tfsdk:"uid"`
	State                 types.String   `tfsdk:"state"`
	Timeouts              timeouts.Value `tfsdk:"timeouts"`
}

func (m actorModel) ref() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: m.Atespace.ValueString(), Name: m.Name.ValueString()}
}

func (m actorModel) templateRef() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: m.TemplateAtespace.ValueString(), Name: m.Template.ValueString()}
}

func (m actorModel) selector(ctx context.Context) (*ateapi.Selector, diag.Diagnostics) {
	if m.WorkerSelector.IsNull() {
		return nil, nil
	}
	s := &ateapi.Selector{}
	diags := m.WorkerSelector.ElementsAs(ctx, &s.MatchLabels, false)
	return s, diags
}

// fill copies what the server returned into the model.
func (m *actorModel) fill(ctx context.Context, a *ateapi.Actor) (diags diag.Diagnostics) {
	m.UID = types.StringValue(a.GetMetadata().GetUid())
	m.State = types.StringValue(actorState(a))
	m.Template = types.StringValue(a.GetActorTemplate().GetName())
	m.TemplateAtespace = types.StringValue(a.GetActorTemplate().GetAtespace())
	m.WorkerSelector = types.MapNull(types.StringType)
	if labels := a.GetWorkerSelector().GetMatchLabels(); len(labels) > 0 {
		m.WorkerSelector, diags = types.MapValueFrom(ctx, types.StringType, labels)
	}
	return diags
}

func (r *actorResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = typeActor
}

func (r *actorResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	template := nameAttribute("")
	template.PlanModifiers = nil
	template.MarkdownDescription = "Name of the actor's template. A change needs `allow_template_change_to`."
	resp.Schema = schema.Schema{
		MarkdownDescription: "An actor.\n\n" +
			"The provider never resumes, reverts or restarts an actor, and suspends one only for a template change that is " +
			"allowed. A new actor is `SUSPENDED` until something resumes it, for example a request through the router. An " +
			"actor that runs, is suspended or has crashed is not a difference to the configuration.\n\n" +
			"An actor without a [`substrate_egress_policy`](egress_policy.md) cannot reach anything.\n\n" +
			"## Changing the template\n\n" +
			"A template change loses data, no matter whether the actor is running or suspended:\n\n" +
			"- **Lost**: the memory (all processes) and the root filesystem, that is every file outside of a volume.\n" +
			"- **Kept**: the data in the template's volumes, and the actor's name, uid and egress policy.\n\n" +
			"Therefore it is an error, unless `allow_template_change_to` is the name of the new template. If it is allowed, " +
			"the provider suspends a running actor, waits until its snapshot is in durable storage, and changes the " +
			"template. The actor then stays suspended until something resumes it.\n\n" +
			"The volumes of both templates, and the mounts of the containers they share, must be the same. This is checked " +
			"while planning if both templates exist, and otherwise before the actor is suspended.\n\n" +
			"A crashed actor must be reverted to its last snapshot first. That loses everything since then, so the " +
			"provider does not do it: `kubectl ate revert actor <name> -a <atespace>`.\n\n" +
			"Undoing a template change that somebody made by hand is a template change too, and needs the same permission.\n\n" +
			"## Deleting\n\n" +
			"Deleting an actor deletes its snapshots and its external volumes. To delete or replace one, first **apply** " +
			"`deletion_protection = false`, and then delete it.",
		Attributes: map[string]schema.Attribute{
			"atespace": nameAttribute("Atespace of the actor."),
			"name":     nameAttribute("Name of the actor."),
			"template": template,
			"template_atespace": schema.StringAttribute{
				Optional: true, Computed: true, Validators: nameValidators,
				MarkdownDescription: "Atespace of the template. Default: the actor's. A change needs `allow_template_change_to`.",
			},
			"worker_selector": schema.MapAttribute{
				Optional: true, ElementType: types.StringType,
				MarkdownDescription: "Labels that a worker pool must have to run this actor, in addition to those the template " +
					"asks for. At most 10. A change takes effect when the actor is resumed the next time.",
				Validators: []validator.Map{mapvalidator.SizeBetween(1, 10), mapvalidator.NoNullValues()},
			},
			"allow_template_change_to": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Allows a template change, but only to the template with this name. If the template's atespace " +
					"changes too, `atespace/name`. It can stay set: it does not allow the change after that.",
				Validators: []validator.String{stringvalidator.RegexMatches(
					regexp.MustCompile(`^[-a-z0-9]+(/[-a-z0-9]+)?$`), "must be the name of a template, or atespace/name")},
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Whether deleting or replacing the actor is an error. Default `true`. `false` must be applied " +
					"before it has an effect. This does not stop other clients.",
			},
			"uid": uidAttribute(),
			"state": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "State when it was last read, such as `RUNNING`, `SUSPENDED` or `CRASHED`. It changes at any " +
					"time, so do not use it in an `output` or another resource: their plans would not stay empty.",
			},
			"timeouts": timeouts.AttributesAll(ctx),
		},
	}
}

// ModifyPlan refuses what would lose data, before anything is changed.
func (r *actorResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var state, plan actorModel
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if req.Plan.Raw.IsNull() {
		if !resp.Diagnostics.HasError() {
			checkDeletionProtection(&resp.Diagnostics, state)
		}
		return
	}
	var inConfig types.String
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("template_atespace"), &inConfig)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if inConfig.IsNull() {
		plan.TemplateAtespace = plan.Atespace
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("template_atespace"), plan.TemplateAtespace)...)
	}
	if req.State.Raw.IsNull() {
		return
	}
	if !plan.Atespace.Equal(state.Atespace) || !plan.Name.Equal(state.Name) {
		checkDeletionProtection(&resp.Diagnostics, state)
		return
	}
	if resp.Plan.Raw.Equal(req.State.Raw) {
		return
	}
	// The apply reads the actor again and may suspend it.
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("state"), types.StringUnknown())...)

	if plan.Template.Equal(state.Template) && plan.TemplateAtespace.Equal(state.TemplateAtespace) ||
		plan.Template.IsUnknown() || plan.TemplateAtespace.IsUnknown() || plan.AllowTemplateChangeTo.IsUnknown() {
		return // nothing to check, or not before the apply
	}
	ctx, cancel := context.WithTimeout(ctx, shortTimeout)
	defer cancel()
	err := r.checkTemplateChange(ctx, plan, state.templateRef(), state.State.ValueString(), false)
	if err != nil {
		addError(&resp.Diagnostics, "change the template of", typeActor, refID(plan.ref()), err)
	}
}

func checkDeletionProtection(diags *diag.Diagnostics, state actorModel) {
	if state.DeletionProtection.IsNull() || state.DeletionProtection.ValueBool() {
		diags.AddError(fmt.Sprintf("%s %s is protected from deletion", typeActor, refID(state.ref())),
			"Deleting or replacing the actor would delete its snapshots and its external volumes. If that is intended, "+
				"apply deletion_protection = false first, and delete or replace the actor after that.")
	}
}

// checkTemplateChange returns an error unless an actor in the given state may
// get the template that plan names instead of from. The new template may be
// missing only while planning: then the same run may still create it.
func (r *actorResource) checkTemplateChange(ctx context.Context, plan actorModel, from *ateapi.ObjectRef, state string, applying bool) error {
	to := plan.templateRef()
	want := to.Name
	if to.Atespace != from.Atespace {
		want = refID(to)
	}
	if plan.AllowTemplateChangeTo.ValueString() != want {
		return fmt.Errorf("changing the template from %s to %s is not allowed.\n\n"+
			"Lost would be: the actor's memory (all processes) and its root filesystem (every file outside of a volume), "+
			"whether it is running or suspended.\nKept would be: the data in the template's volumes.\n\n"+
			"A running actor would be suspended first, and stay suspended. If all this is intended, set "+
			"allow_template_change_to = %q", refID(from), refID(to), want)
	}
	if state == "CRASHED" {
		return fmt.Errorf("the actor has crashed, and its template can only be changed after it was reverted to its last "+
			"snapshot. That loses everything since then, so the provider does not do it. To do it yourself:\n\n"+
			"kubectl ate revert actor %s -a %s", plan.Name.ValueString(), plan.Atespace.ValueString())
	}

	next, err := getTemplate(ctx, r.client, to)
	if client.Code(err) == codes.NotFound && !applying {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the new template %s: %s", refID(to), client.Describe(err))
	}
	old, err := getTemplate(ctx, r.client, from)
	if client.Code(err) == codes.NotFound {
		return nil // nothing to compare with; the server does the same
	}
	if err != nil {
		return fmt.Errorf("reading the current template %s: %s", refID(from), client.Describe(err))
	}
	return checkSameVolumes(old, next, state)
}

// checkSameVolumes applies the server's rules for a template change. The server
// checks them only after the actor was suspended.
func checkSameVolumes(old, next *ateapi.ActorTemplate, state string) error {
	const hint = "The actor's data is stored by volume and mount path, so these must be the same in both templates, in the " +
		"same order. A new actor is needed for another layout"
	if !slices.EqualFunc(old.GetVolumes(), next.GetVolumes(), equalProto) {
		return errors.New("the volumes of the new template differ from those of the current one. " + hint)
	}
	for _, c := range old.GetContainers() {
		i := slices.IndexFunc(next.GetContainers(), func(n *ateapi.Container) bool { return n.GetName() == c.GetName() })
		if i >= 0 && !slices.EqualFunc(c.GetVolumeMounts(), next.GetContainers()[i].GetVolumeMounts(), equalProto) {
			return fmt.Errorf("the volumeMounts of container %q in the new template differ from those in the current one. %s", c.GetName(), hint)
		}
	}
	location := func(t *ateapi.ActorTemplate) string {
		return strings.TrimRight(t.GetSnapshotConfig().GetStorageLocation(), "/")
	}
	if state != "SUSPENDED" && location(old) != location(next) {
		// One may be empty and the other the server's default, which only the
		// server knows. It decides once the actor is suspended.
		return errors.New("the snapshotConfig.storageLocation of the new template differs from that of the current one, and the " +
			"server refuses to move an actor's snapshots. If both mean the same place, suspend the actor yourself and try again")
	}
	return nil
}

func equalProto[T proto.Message](a, b T) bool { return proto.Equal(a, b) }

func (r *actorResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m actorModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Create(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	selector, diags := m.selector(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ref()
	a, err := r.client.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:       &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		ActorTemplate:  m.templateRef(),
		WorkerSelector: selector,
	}})
	if err != nil {
		addError(&resp.Diagnostics, "create", typeActor, refID(ref), err)
		return
	}
	resp.Diagnostics.Append(m.fill(ctx, a)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// get reads the actor once.
func (r *actorResource) get(ctx context.Context, ref *ateapi.ObjectRef) (*ateapi.Actor, error) {
	return r.client.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref})
}

func (r *actorResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m actorModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Read(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	a, err := client.Read(ctx, func(ctx context.Context) (*ateapi.Actor, error) { return r.get(ctx, m.ref()) })
	if client.Code(err) == codes.NotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		addError(&resp.Diagnostics, "read", typeActor, refID(m.ref()), err)
		return
	}
	if !m.UID.IsNull() && m.UID.ValueString() != a.GetMetadata().GetUid() {
		resp.State.RemoveResource(ctx) // another object under the same name
		return
	}
	if m.DeletionProtection.IsNull() { // import
		m.DeletionProtection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(m.fill(ctx, a)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *actorResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m, state actorModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout, diags := m.Timeouts.Update(ctx, longTimeout)
	resp.Diagnostics.Append(diags...)
	selector, diags := m.selector(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	a, suspended, err := r.update(ctx, m, selector, state.UID.ValueString())
	if err != nil {
		if suspended {
			err = fmt.Errorf("%s\n\nThe provider has suspended the actor for the template change and does not resume it. "+
				"Unless its template was changed, nothing is lost: it continues where it was when something resumes it", client.Describe(err))
		}
		addError(&resp.Diagnostics, "update", typeActor, refID(m.ref()), err)
		return
	}
	resp.Diagnostics.Append(m.fill(ctx, a)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// update gives the actor with the given uid the template and selector of the
// plan. It starts again if anything changed the actor meanwhile, for example a
// request that resumed it. It also reports whether it has suspended the actor.
func (r *actorResource) update(ctx context.Context, m actorModel, selector *ateapi.Selector, uid string) (out *ateapi.Actor, suspended bool, err error) {
	ref, template := m.ref(), m.templateRef()
	err = client.Retry(ctx, func(ctx context.Context) error {
		a, err := r.get(ctx, ref)
		if err != nil {
			return err
		}
		for {
			if a.GetMetadata().GetUid() != uid {
				return errors.New("somebody deleted the actor and created another one under its name; it was not changed")
			}
			if proto.Equal(a.GetActorTemplate(), template) {
				break
			}
			if err := r.checkTemplateChange(ctx, m, a.GetActorTemplate(), actorState(a), true); err != nil {
				return err
			}
			switch a.GetStatus().GetState() {
			case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
			case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
				// Also for SUSPENDING: it finishes a suspend that was broken off.
				resp, err := r.client.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: ref, Options: &ateapi.SuspendOptions{
					Mode: ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS, Uid: uid, Version: a.GetMetadata().GetVersion(),
				}})
				if err != nil {
					return err
				}
				a, suspended = resp.GetActor(), true
				continue
			case ateapi.ActorState_ACTOR_STATE_DELETING:
				return errors.New("the actor is being deleted")
			default: // RESUMING, REVERTING
				return fmt.Errorf("the actor is %s: %w", actorState(a), client.ErrAgain)
			}
			break
		}
		// From the object just read, so that fields the provider does not manage
		// keep their values: the server clears those that are left out.
		next := proto.CloneOf(a)
		next.ActorTemplate, next.WorkerSelector = template, selector
		if proto.Equal(a, next) {
			out = a
			return nil
		}
		out, err = r.client.UpdateActor(ctx, &ateapi.UpdateActorRequest{Actor: next})
		return err
	})
	return out, suspended, err
}

func (r *actorResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m actorModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Delete(ctx, longTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The plan does not notice a replacement that comes from outside of the
	// resource, such as -replace or replace_triggered_by.
	if checkDeletionProtection(&resp.Diagnostics, m); resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref, uid := m.ref(), m.UID.ValueString()
	err := deleteByUID(ctx, uid,
		func(ctx context.Context) (string, error) {
			a, err := r.get(ctx, ref)
			return a.GetMetadata().GetUid(), err
		},
		func(ctx context.Context) error {
			_, err := r.client.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref, Options: &ateapi.DeleteOptions{Uid: uid}})
			return err
		})
	if err != nil {
		addError(&resp.Diagnostics, "delete", typeActor, refID(ref), err)
	}
}

func (r *actorResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importParts(ctx, req, resp, "atespace", "name")
}
