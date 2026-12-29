package provider

import (
	"regexp"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAtespace(t *testing.T) {
	f := newFakeAte(t)
	unitTest(t, f,
		// Every step also checks that the plan after the apply is empty.
		resource.TestStep{Config: atespaceConfig, Check: resource.TestCheckResourceAttrSet("substrate_atespace.a", "uid")},
		resource.TestStep{ResourceName: "substrate_atespace.a", ImportState: true, ImportStateId: "team-a",
			ImportStateVerify: true, ImportStateVerifyIdentifierAttribute: "name"},
		resource.TestStep{ // only the timeouts change
			Config: `resource "substrate_atespace" "a" {
				name     = "team-a"
				timeouts = { delete = "1m" }
			}`,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("substrate_atespace.a", plancheck.ResourceActionUpdate)}},
		},
		resource.TestStep{
			Config: `resource "substrate_atespace" "a" { name = "team-b" }`,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("substrate_atespace.a", plancheck.ResourceActionDestroyBeforeCreate)}},
		},
	)
	want := []string{"CreateAtespace", "DeleteAtespace", "CreateAtespace", "DeleteAtespace"}
	if got := f.takeCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
}

func TestAtespace_invalidName(t *testing.T) {
	unitTest(t, newFakeAte(t), resource.TestStep{
		Config: `resource "substrate_atespace" "a" { name = "Team_A" }`, ExpectError: regexp.MustCompile("DNS label")})
}

func TestAtespace_deletedOutside(t *testing.T) {
	f := newFakeAte(t)
	unitTest(t, f,
		resource.TestStep{Config: atespaceConfig},
		resource.TestStep{PreConfig: func() { f.edit(func() { delete(f.atespaces, "team-a") }) }, Config: atespaceConfig,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("substrate_atespace.a", plancheck.ResourceActionCreate)}}},
		// Gone already when it is to be deleted.
		resource.TestStep{PreConfig: func() {
			f.edit(func() { f.before["DeleteAtespace"] = func() { f.edit(func() { delete(f.atespaces, "team-a") }) } })
		}, Config: atespaceConfig, Destroy: true},
	)
}

// Another atespace under the same name is not taken over, and not deleted.
func TestAtespace_recreatedOutside(t *testing.T) {
	f := newFakeAte(t)
	unitTest(t, f,
		resource.TestStep{Config: atespaceConfig},
		resource.TestStep{PreConfig: func() { f.addAtespace("team-a") }, Config: atespaceConfig,
			ExpectError: match("tofu import substrate_atespace.<name> team-a")},
	)
	if f.atespaces["team-a"] == nil {
		t.Error("the other atespace was deleted")
	}
}

// The same, noticed only while deleting.
func TestAtespace_recreatedBeforeDelete(t *testing.T) {
	f := newFakeAte(t)
	unitTest(t, f,
		resource.TestStep{Config: atespaceConfig},
		resource.TestStep{PreConfig: func() {
			f.edit(func() { f.before["DeleteAtespace"] = func() { f.addAtespace("team-a") } })
		}, Config: atespaceConfig, Destroy: true},
	)
	if f.atespaces["team-a"] == nil {
		t.Error("the other atespace was deleted")
	}
}

func TestAtespace_notEmpty(t *testing.T) {
	f := newFakeAte(t)
	unitTest(t, f,
		resource.TestStep{Config: atespaceConfig},
		resource.TestStep{PreConfig: func() { f.edit(func() { f.actors["team-a/x"] = &ateapi.Actor{} }) }, Config: atespaceConfig,
			Destroy: true, ExpectError: match("FailedPrecondition: Atespace team-a is not empty")},
		resource.TestStep{PreConfig: func() { f.edit(func() { delete(f.actors, "team-a/x") }) }, Config: atespaceConfig},
	)
}

func TestAtespace_createUncertain(t *testing.T) {
	f := newFakeAte(t)
	f.fail["CreateAtespace"] = []error{status.Error(codes.Unavailable, "connection lost")}
	unitTest(t, f, resource.TestStep{Config: atespaceConfig, ExpectError: match("may have been created all the same")})
}
