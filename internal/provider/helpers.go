package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/grpc/codes"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

// Default timeouts. They are meant to end before the time limit of whatever
// runs OpenTofu, so that it can still report the error and save its state.
const (
	shortTimeout = 5 * time.Minute
	longTimeout  = 10 * time.Minute
)

// withClient is embedded by every resource.
type withClient struct {
	client *client.Client
}

func (w *withClient) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return // not configured yet, e.g. during validation
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *client.Client, got %T", req.ProviderData))
		return
	}
	w.client = c
}

// Atespace, template and actor names are DNS labels.
var nameValidators = []validator.String{stringvalidator.RegexMatches(
	regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`),
	"must be a DNS label: at most 63 lower case letters, digits and '-', beginning and ending with a letter or digit")}

// nameAttribute is a part of a resource's identity.
func nameAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Required:            true,
		MarkdownDescription: description + " Changing it replaces the resource.",
		Validators:          nameValidators,
		PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
	}
}

func uidAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Computed:            true,
		MarkdownDescription: "Unique ID the server gave this object. An object recreated under the same name has another one.",
		PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
	}
}

// addError reports a failed operation on one object, with the server's message.
func addError(diags *diag.Diagnostics, verb, typeName, id string, err error) {
	detail := client.Describe(err)
	switch {
	case verb == "create" && client.Code(err) == codes.AlreadyExists:
		detail += fmt.Sprintf("\n\nThe object was not created by this configuration, or its state was lost. The provider does "+
			"not take it over by itself. To manage it, import it: tofu import %s.<name> %s", typeName, id)
	case verb == "create" && (client.Code(err) == codes.Unavailable || client.Code(err) == codes.DeadlineExceeded):
		detail += "\n\nThe object may have been created all the same. If the next run says that it already exists, import it."
	}
	diags.AddError(fmt.Sprintf("Cannot %s %s %s", verb, typeName, id), detail)
}

// importParts imports an ID whose parts, separated by slashes, are the values
// of attrs.
func importParts(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse, attrs ...string) {
	parts := strings.Split(req.ID, "/")
	valid := len(parts) == len(attrs)
	for _, p := range parts {
		valid = valid && p != ""
	}
	if !valid {
		resp.Diagnostics.AddError("Invalid import ID", fmt.Sprintf("Expected %s, got %q.", strings.Join(attrs, "/"), req.ID))
		return
	}
	for i, attr := range attrs {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attr), parts[i])...)
	}
}

// deleteByUID deletes the object with the given uid. current returns the uid of
// the object that has the name now, and del must send uid as a precondition. An
// object that is gone, or replaced by another one under its name, is success.
func deleteByUID(ctx context.Context, uid string, current func(context.Context) (string, error), del func(context.Context) error) error {
	return client.Retry(ctx, func(ctx context.Context) error {
		now, err := current(ctx)
		if client.Code(err) == codes.NotFound || err == nil && now != uid {
			return nil
		}
		if err != nil {
			return err
		}
		if err := del(ctx); client.Code(err) != codes.NotFound {
			return err
		}
		return nil
	})
}

// planUIDOfPolicy plans an unknown uid for every update of a policy, because an
// update takes over a policy that was recreated by hand, but only if there is
// anything to update.
func planUIDOfPolicy(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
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
