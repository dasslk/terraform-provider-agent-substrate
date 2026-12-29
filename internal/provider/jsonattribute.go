package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// jsonValidator checks a protojson attribute while planning.
type jsonValidator struct {
	what  string
	check func(string) error
}

func (v jsonValidator) Description(context.Context) string {
	return "must be " + v.what + " in protojson"
}
func (v jsonValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v jsonValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := v.check(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Not "+v.what, err.Error())
	}
}

// sameJSON plans no change if the configuration only writes the state's content
// differently. Otherwise it plans a change, or a replacement.
type sameJSON struct {
	same    func(a, b string) bool
	replace bool
}

func (sameJSON) Description(context.Context) string {
	return "Compares the content, not how it is written."
}
func (m sameJSON) MarkdownDescription(ctx context.Context) string { return m.Description(ctx) }

func (m sameJSON) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.Equal(req.StateValue) {
		return
	}
	if !req.PlanValue.IsUnknown() && m.same(req.PlanValue.ValueString(), req.StateValue.ValueString()) {
		resp.PlanValue = req.StateValue
		return
	}
	resp.RequiresReplace = m.replace
}
