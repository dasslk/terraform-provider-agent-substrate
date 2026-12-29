package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

const typeActorTemplate = "substrate_actor_template"

// cleanupTimeout bounds the removal of a template whose golden snapshot failed.
const cleanupTimeout = 2 * time.Minute

var _ resource.ResourceWithImportState = &actorTemplateResource{}

type actorTemplateResource struct{ withClient }

func newActorTemplateResource() resource.Resource { return &actorTemplateResource{} }

type actorTemplateModel struct {
	Atespace      types.String   `tfsdk:"atespace"`
	Name          types.String   `tfsdk:"name"`
	SpecJSON      types.String   `tfsdk:"spec_json"`
	WaitForGolden types.Bool     `tfsdk:"wait_for_golden_snapshot"`
	UID           types.String   `tfsdk:"uid"`
	Timeouts      timeouts.Value `tfsdk:"timeouts"`
}

func (m actorTemplateModel) ref() *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: m.Atespace.ValueString(), Name: m.Name.ValueString()}
}

func refID(ref *ateapi.ObjectRef) string { return ref.GetAtespace() + "/" + ref.GetName() }

func (r *actorTemplateResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = typeActorTemplate
}

func (r *actorTemplateResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An actor template: the images, volumes and settings that actors are started from.\n\n" +
			"Templates are immutable, so every change replaces the template. Give each version a **name of its own**, made " +
			"from the content, and set **`create_before_destroy`**, as in the example. Then the new template is created " +
			"first, the actors that refer to it are changed, and the old one is deleted last.\n\n" +
			"## Deleting a template that is in use\n\n" +
			"The server would allow it, and break the actors: a running one could no longer be suspended, a suspended one " +
			"not be resumed, and one that still borrows the template's golden snapshot would crash. An actor borrows it from " +
			"its creation until it is first suspended, even if it was given another template in between.\n\n" +
			"The provider therefore lists the actors of **all** atespaces before it deletes a template, and refuses if one " +
			"depends on it. This needs the global viewer role. If the actors cannot be listed, it refuses too.\n\n" +
			"~> The check and the delete are two calls. An actor that is created, or given this template, between them is " +
			"missed.",
		Attributes: map[string]schema.Attribute{
			"atespace": nameAttribute("Atespace of the template."),
			"name":     nameAttribute("Name of the template."),
			"spec_json": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The [`ActorTemplate`](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/reference/api-guide.md#2-actortemplate-the-workload-blueprint) " +
					"without `metadata` and `status`, written with `jsonencode()`. Unknown fields are an error while planning. " +
					"A change replaces the template, unless it only changes how the same content is written.\n\n" +
					"The value is stored in the state in clear text, so do not put secrets into `env`; use egress credential injection.",
				Validators:    []validator.String{jsonValidator{"an actor template", func(s string) error { _, err := parseSpec(s); return err }}},
				PlanModifiers: []planmodifier.String{sameJSON{same: sameSpec, replace: true}},
			},
			"wait_for_golden_snapshot": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Whether creating the template waits until its golden snapshot is ready. Default `true`. An " +
					"actor created earlier starts without it. Without effect if the template disables golden snapshots.\n\n" +
					"If the snapshot fails or is not ready within the `create` timeout (default 10 minutes), the template is " +
					"deleted again and the error says why. A golden snapshot needs a free worker.",
			},
			"uid":      uidAttribute(),
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Create: true, Read: true, Delete: true}),
		},
	}
}

func getTemplate(ctx context.Context, c *client.Client, ref *ateapi.ObjectRef) (*ateapi.ActorTemplate, error) {
	return client.Read(ctx, func(ctx context.Context) (*ateapi.ActorTemplate, error) {
		return c.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: ref})
	})
}

func (r *actorTemplateResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m actorTemplateModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Create(ctx, longTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ref()
	tmpl, err := parseSpec(m.SpecJSON.ValueString())
	if err != nil {
		addError(&resp.Diagnostics, "create", typeActorTemplate, refID(ref), err)
		return
	}
	tmpl.Metadata = &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name}
	created, err := r.client.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl})
	if err != nil {
		addError(&resp.Diagnostics, "create", typeActorTemplate, refID(ref), err)
		return
	}
	uid := created.GetMetadata().GetUid()
	m.UID = types.StringValue(uid)

	if m.WaitForGolden.ValueBool() {
		if err := r.waitForGolden(ctx, ref, created); err != nil {
			// Kept, it would be tainted: with create_before_destroy the next run
			// would try to create it again under the same name, for ever.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(outer), cleanupTimeout)
			defer cancel()
			cleanup := "The template was deleted again, so the next run can create it anew."
			if cerr := deleteTemplate(cleanupCtx, r.client, ref, uid); cerr != nil {
				cleanup = "The template could not be deleted again and stays in the state, marked for replacement: " + client.Describe(cerr)
				resp.Diagnostics.Append(resp.State.Set(outer, &m)...)
			}
			resp.Diagnostics.AddError("No golden snapshot for "+typeActorTemplate+" "+refID(ref), client.Describe(err)+"\n\n"+cleanup)
			return
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// waitForGolden waits until the server has taken the golden snapshot of t, which
// was just created.
func (r *actorTemplateResource) waitForGolden(ctx context.Context, ref *ateapi.ObjectRef, t *ateapi.ActorTemplate) error {
	uid := t.GetMetadata().GetUid()
	for {
		if t.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode() == ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED {
			return nil
		}
		golden := t.GetStatus().GetGoldenSnapshotStatus()
		if golden.GetErrorMessage() != "" {
			return errors.New("The server gave up: " + golden.GetErrorMessage()) //nolint:staticcheck // shown to the user as it is
		}
		if golden.GetGoldenTag() != nil {
			return nil
		}
		if !client.Sleep(ctx, client.PollInterval) {
			return r.goldenTimeout(ctx, ref, uid)
		}
		next, err := getTemplate(ctx, r.client, ref)
		switch {
		case ctx.Err() != nil || client.Code(err) == codes.DeadlineExceeded: // the server may notice it first
			return r.goldenTimeout(ctx, ref, uid)
		case err != nil:
			return fmt.Errorf("waiting for the golden snapshot: %w", err)
		case next.GetMetadata().GetUid() != uid:
			return errors.New("somebody replaced the template while the provider waited for its golden snapshot")
		}
		t = next
	}
}

func (r *actorTemplateResource) goldenTimeout(ctx context.Context, ref *ateapi.ObjectRef, uid string) error {
	cause := cmp.Or(ctx.Err(), context.DeadlineExceeded)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	state := "it does not exist (yet)"
	golden := &ateapi.ObjectRef{Atespace: ref.Atespace, Name: uid}
	if a, err := r.client.GetActor(ctx, &ateapi.GetActorRequest{Actor: golden}); err == nil {
		state = "its state is " + actorState(a)
	} else if client.Code(err) != codes.NotFound {
		state = "its state is unknown (" + client.Describe(err) + ")"
	}
	return fmt.Errorf("the golden snapshot was not ready in time (%w). The golden actor %s takes it; %s. It needs a free worker "+
		"that matches the template's workerSelector and has room for its resources. If there is one, raise the create timeout",
		cause, refID(golden), state)
}

// actorState is the state without the enum's prefix, for example RUNNING.
func actorState(a *ateapi.Actor) string {
	return strings.TrimPrefix(a.GetStatus().GetState().String(), "ACTOR_STATE_")
}

func (r *actorTemplateResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m actorTemplateModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Read(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	live, err := getTemplate(ctx, r.client, m.ref())
	if client.Code(err) == codes.NotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		addError(&resp.Diagnostics, "read", typeActorTemplate, refID(m.ref()), err)
		return
	}
	uid := live.GetMetadata().GetUid()
	switch {
	case m.UID.IsNull(): // import
		spec, err := specJSON(live)
		if err != nil {
			addError(&resp.Diagnostics, "read", typeActorTemplate, refID(m.ref()), err)
			return
		}
		m.SpecJSON, m.UID = types.StringValue(spec), types.StringValue(uid)
	case m.UID.ValueString() != uid:
		resp.State.RemoveResource(ctx) // another object under the same name
		return
	}
	// The same uid means the same content: a template cannot change. What the
	// server returns can, when an upgrade adds a default, and comparing it would
	// then replace every template.
	if m.WaitForGolden.IsNull() {
		m.WaitForGolden = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// Update stores arguments that only concern the provider.
func (r *actorTemplateResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m actorTemplateModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
	}
}

func (r *actorTemplateResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m actorTemplateModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, diags := m.Timeouts.Delete(ctx, shortTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := deleteTemplate(ctx, r.client, m.ref(), m.UID.ValueString()); err != nil {
		addError(&resp.Diagnostics, "delete", typeActorTemplate, refID(m.ref()), err)
	}
}

func (r *actorTemplateResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importParts(ctx, req, resp, "atespace", "name")
}

// deleteTemplate deletes the template with the given uid, unless an actor
// depends on it. The server does not check that.
func deleteTemplate(ctx context.Context, c *client.Client, ref *ateapi.ObjectRef, uid string) error {
	return deleteByUID(ctx, uid,
		func(ctx context.Context) (string, error) {
			t, err := c.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{ActorTemplate: ref})
			return t.GetMetadata().GetUid(), err
		},
		func(ctx context.Context) error {
			if err := checkTemplateUnused(ctx, c, ref, uid); err != nil {
				return err
			}
			_, err := c.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{
				ActorTemplate: ref, Options: &ateapi.DeleteOptions{Uid: uid},
			})
			return err
		})
}

func checkTemplateUnused(ctx context.Context, c *client.Client, ref *ateapi.ObjectRef, uid string) error {
	var using, borrowing []string
	for token := ""; ; {
		page, err := c.ListActors(ctx, &ateapi.ListActorsRequest{Options: &ateapi.ListOptions{PageSize: 1000, PageToken: token}})
		if err != nil {
			return fmt.Errorf("the template was not deleted, because the provider could not check whether actors in any atespace "+
				"depend on it (this needs the global viewer role): %s", client.Describe(err))
		}
		for _, a := range page.GetActors() {
			id := a.GetMetadata().GetAtespace() + "/" + a.GetMetadata().GetName()
			switch {
			case a.GetMetadata().GetAtespace() == ref.Atespace && a.GetMetadata().GetName() == uid:
				// The template's own golden actor, deleted with it.
			case refID(a.GetActorTemplate()) == refID(ref):
				using = append(using, id)
			case borrowsGolden(a, ref.Atespace, uid):
				borrowing = append(borrowing, id)
			}
		}
		if token = page.GetNextPageToken(); token == "" {
			break
		}
	}
	if len(using)+len(borrowing) == 0 {
		return nil
	}
	msg := "the template was not deleted, because actors depend on it and would break."
	if len(using) > 0 {
		msg += "\nThese use it: " + some(using) + ". Give them another template, or delete them, first."
	}
	if len(borrowing) > 0 {
		msg += "\nThese use another template by now, but still start from this one's golden snapshot: " + some(borrowing) +
			". That ends when they are first suspended after running. Resume and suspend them once, or delete them."
	}
	return errors.New(msg)
}

// borrowsGolden reports whether a still holds the golden snapshot of the
// template with this uid. The golden tag has the uid as its name.
func borrowsGolden(a *ateapi.Actor, atespace, uid string) bool {
	if src := a.GetSourceTag(); src != nil && (src.GetAtespace() != atespace || src.GetName() != uid) {
		return false // it borrows from a tag somebody made, which stays
	}
	return slices.ContainsFunc(a.GetStatus().GetSnapshots(), func(s *ateapi.Snapshot) bool {
		return s.GetOwner() == ateapi.SnapshotOwner_SNAPSHOT_OWNER_TAG && s.GetActorTemplateUid() == uid
	})
}

// some lists up to ten names.
func some(names []string) string {
	const limit = 10
	if len(names) > limit {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
	}
	return strings.Join(names, ", ")
}
