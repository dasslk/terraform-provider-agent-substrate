package provider

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	accessAddr = "substrate_atespace_access_policy.p"

	testBindings = `{
  owner  = ["user:system:serviceaccount:example:deployer"]
  viewer = ["user:bob@example.com", "user:alice@example.com"]
}`
	testMembers = "owner=user:system:serviceaccount:example:deployer viewer=user:alice@example.com,user:bob@example.com"
)

func accessConfig(bindings string) string {
	return atespaceConfig + fmt.Sprintf(`
resource "substrate_atespace_access_policy" "p" {
  atespace = substrate_atespace.a.name
  bindings = %s
}
`, bindings)
}

// wantBindings compares the bindings on the server, in any order.
func wantBindings(f *fakeAte, want string) resource.TestCheckFunc {
	return check(func() error {
		var have []string
		for _, b := range f.accessPolicies["team-a"].GetBindings() {
			members := slices.Sorted(slices.Values(b.Members))
			have = append(have, b.Role+"="+strings.Join(members, ","))
		}
		slices.Sort(have)
		if got := strings.Join(have, " "); got != want {
			return fmt.Errorf("bindings are %q, want %q", got, want)
		}
		return nil
	})
}

// addAccessPolicy creates one behind the provider's back.
func (f *fakeAte) addAccessPolicy(atespace string, bindings ...*ateapi.Binding) {
	f.edit(func() {
		m := &ateapi.ResourceMetadata{Name: "default"}
		stampCreate(m)
		f.accessPolicies[atespace] = &ateapi.AccessPolicy{Metadata: m, Bindings: bindings}
	})
}

func TestAtespaceAccessPolicy(t *testing.T) {
	f := newFakeAte(t)
	cfg := accessConfig(testBindings)
	unitTest(t, f,
		resource.TestStep{Config: cfg, Check: resource.ComposeTestCheckFunc(
			wantBindings(f, testMembers),
			resource.TestCheckResourceAttrSet(accessAddr, "uid"),
			resource.TestCheckResourceAttr(accessAddr, "unknown_fields", ""),
		)},
		// The order on the server says nothing.
		resource.TestStep{PreConfig: func() {
			f.edit(func() {
				b := f.accessPolicies["team-a"].Bindings
				slices.Reverse(b)
				slices.Reverse(b[0].Members)
				slices.Reverse(b[1].Members)
			})
		}, Config: cfg, PlanOnly: true},
		resource.TestStep{ResourceName: accessAddr, ImportState: true, ImportStateId: "team-a",
			ImportStateVerify: true, ImportStateVerifyIdentifierAttribute: "atespace"},
		resource.TestStep{Config: accessConfig(`{ editor = ["user:carol@example.com"] }`),
			ConfigPlanChecks: expectAction(accessAddr, plancheck.ResourceActionUpdate),
			Check:            wantBindings(f, "editor=user:carol@example.com")},
		resource.TestStep{Config: accessConfig(`{}`), Check: wantBindings(f, "")},
		resource.TestStep{Config: accessConfig(`{}`), PlanOnly: true},
		// Destroying the policy alone leaves the atespace.
		resource.TestStep{Config: atespaceConfig, Check: check(func() error {
			if f.accessPolicies["team-a"] != nil || f.atespaces["team-a"] == nil {
				return fmt.Errorf("only the policy should be gone")
			}
			return nil
		})},
	)
	wantCalls(t, f, "CreateAtespace", "CreateAtespaceAccessPolicy", "UpdateAtespaceAccessPolicy", "UpdateAtespaceAccessPolicy",
		"DeleteAtespaceAccessPolicy", "DeleteAtespace")
}

// A policy that exists is never overwritten by a create.
func TestAtespaceAccessPolicy_import(t *testing.T) {
	f := newFakeAte(t)
	f.addAtespace("team-a")
	f.addAccessPolicy("team-a", &ateapi.Binding{Role: "viewer", Members: []string{"user:bob@example.com", "user:alice@example.com"}})
	cfg := `
resource "substrate_atespace_access_policy" "p" {
  atespace = "team-a"
  bindings = { viewer = ["user:alice@example.com", "user:bob@example.com"] }
}
`
	unitTest(t, f,
		resource.TestStep{Config: cfg, ExpectError: match("import it: tofu import substrate_atespace_access_policy.<name> team-a")},
		resource.TestStep{PreConfig: func() {
			f.edit(func() {
				if v := f.accessPolicies["team-a"].Metadata.Version; v != 1 {
					t.Errorf("the existing policy was changed: version %d", v)
				}
			})
		}, Config: cfg + `
			import {
				to = substrate_atespace_access_policy.p
				id = "team-a"
			}`},
		resource.TestStep{Config: cfg, PlanOnly: true},
	)
	wantCalls(t, f, "CreateAtespaceAccessPolicy", "DeleteAtespaceAccessPolicy")
}

func TestAtespaceAccessPolicy_invalid(t *testing.T) {
	f := newFakeAte(t)
	for bindings, want := range map[string]string{
		`{ admin = ["user:a"] }`:            "value must be one of",
		`{ owner = [] }`:                    "at least 1 elements",
		`{ owner = null }`:                  "null",
		`{ owner = [null] }`:                "null",
		`{ owner = ["alice@example.com"] }`: "Invalid member",
		`{ owner = ["user: "] }`:            "Invalid member",
		`{ owner = ["user:*"] }`:            "Invalid member",
		`{ owner = ["user:a\nb"] }`:         "Invalid member",
		`{ owner = ["user:${join("", [for i in range(508) : "a"])}"] }`: "at most 512",
	} {
		t.Run(bindings, func(t *testing.T) {
			unitTest(t, f, resource.TestStep{Config: accessConfig(bindings), PlanOnly: true, ExpectError: match(want)})
		})
	}
}

func TestAtespaceAccessPolicy_missingAtespace(t *testing.T) {
	f := newFakeAte(t)
	unitTest(t, f, resource.TestStep{Config: `
resource "substrate_atespace_access_policy" "p" {
  atespace = "team-a"
  bindings = {}
}
`, ExpectError: match("FailedPrecondition: parent Atespace does not exist")})
}

// A value known only during apply is accepted.
func TestAtespaceAccessPolicy_unknownValues(t *testing.T) {
	f := newFakeAte(t)
	cfg := `
resource "terraform_data" "m" { input = "user:alice@example.com" }
` + accessConfig(`{ viewer = [terraform_data.m.output] }`)
	unitTest(t, f, resource.TestStep{Config: cfg, Check: wantBindings(f, "viewer=user:alice@example.com")})
}

// Every kind of change by hand is found and undone.
func TestAtespaceAccessPolicy_drift(t *testing.T) {
	for name, change := range map[string]func(*ateapi.AccessPolicy){
		"member added":   func(p *ateapi.AccessPolicy) { p.Bindings[0].Members = append(p.Bindings[0].Members, "user:mallory") },
		"member removed": func(p *ateapi.AccessPolicy) { p.Bindings[1].Members = p.Bindings[1].Members[1:] },
		"member changed": func(p *ateapi.AccessPolicy) { p.Bindings[0].Members[0] = "user:mallory" },
		"binding added": func(p *ateapi.AccessPolicy) {
			p.Bindings = append(p.Bindings, &ateapi.Binding{Role: "editor", Members: []string{"user:mallory"}})
		},
		"binding removed":       func(p *ateapi.AccessPolicy) { p.Bindings = p.Bindings[1:] },
		"all removed":           func(p *ateapi.AccessPolicy) { p.Bindings = nil },
		"role changed":          func(p *ateapi.AccessPolicy) { p.Bindings[1].Role = "editor" },
		"unknown binding field": func(p *ateapi.AccessPolicy) { addUnknownBindingField(p.Bindings[0]) },
		"unknown policy field": func(p *ateapi.AccessPolicy) {
			b := &ateapi.Binding{}
			addUnknownBindingField(b)
			p.ProtoReflect().SetUnknown(b.ProtoReflect().GetUnknown())
		},
		"recreated": func(p *ateapi.AccessPolicy) {
			stampCreate(p.Metadata)
			p.Bindings = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAte(t)
			cfg := accessConfig(testBindings)
			unitTest(t, f,
				resource.TestStep{Config: cfg},
				resource.TestStep{PreConfig: func() { f.edit(func() { change(f.accessPolicies["team-a"]) }) }, Config: cfg,
					ConfigPlanChecks: expectAction(accessAddr, plancheck.ResourceActionUpdate),
					Check: resource.ComposeTestCheckFunc(wantBindings(f, testMembers), check(func() error {
						if u := unknownInPolicy(f.accessPolicies["team-a"]); len(u) > 0 {
							return fmt.Errorf("unknown fields are left: %x", u)
						}
						return nil
					}))},
			)
			wantCalls(t, f, "CreateAtespace", "CreateAtespaceAccessPolicy", "UpdateAtespaceAccessPolicy",
				"DeleteAtespaceAccessPolicy", "DeleteAtespace")
		})
	}
}

func TestAtespaceAccessPolicy_deletedOutside(t *testing.T) {
	f := newFakeAte(t)
	cfg := accessConfig(testBindings)
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		resource.TestStep{PreConfig: func() { f.edit(func() { delete(f.accessPolicies, "team-a") }) }, Config: cfg,
			ConfigPlanChecks: expectAction(accessAddr, plancheck.ResourceActionCreate)},
		// Recreated with the same bindings: nothing to do.
		resource.TestStep{PreConfig: func() { f.edit(func() { stampCreate(f.accessPolicies["team-a"].Metadata) }) }, Config: cfg,
			ConfigPlanChecks: expectAction(accessAddr, plancheck.ResourceActionNoop)},
	)
	if len(f.accessPolicies) != 0 {
		t.Error("the recreated policy was not deleted")
	}
}

// A field that an upgraded server adds to every answer settles after one apply.
func TestAtespaceAccessPolicy_newDefaults(t *testing.T) {
	f := newFakeAte(t)
	cfg := accessConfig(testBindings)
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		resource.TestStep{PreConfig: func() { f.edit(func() { f.newDefaults = true }) }, Config: cfg,
			ConfigPlanChecks: expectAction(accessAddr, plancheck.ResourceActionUpdate)},
		resource.TestStep{Config: cfg, PlanOnly: true},
	)
	wantCalls(t, f, "CreateAtespace", "CreateAtespaceAccessPolicy", "UpdateAtespaceAccessPolicy",
		"DeleteAtespaceAccessPolicy", "DeleteAtespace")
}

func TestAtespaceAccessPolicy_conflicts(t *testing.T) {
	f := newFakeAte(t)
	a, b := accessConfig(`{ viewer = ["user:a"] }`), accessConfig(`{ viewer = ["user:b"] }`)
	unitTest(t, f,
		resource.TestStep{Config: a},
		// Changed, and even recreated, between the read and the update.
		resource.TestStep{PreConfig: func() {
			f.before["UpdateAtespaceAccessPolicy"] = func() {
				f.edit(func() { stampUpdate(f.accessPolicies["team-a"].Metadata) })
				f.before["UpdateAtespaceAccessPolicy"] = func() {
					f.edit(func() { stampCreate(f.accessPolicies["team-a"].Metadata) })
				}
			}
		}, Config: b, Check: wantBindings(f, "viewer=user:b")},
		resource.TestStep{PreConfig: func() {
			f.before["UpdateAtespaceAccessPolicy"] = func() { f.edit(func() { delete(f.accessPolicies, "team-a") }) }
		}, Config: a, ExpectError: match("NotFound: AccessPolicy not found")},
		resource.TestStep{Config: a},
		// A principal that lost its role cannot read: that is not "gone".
		resource.TestStep{PreConfig: func() {
			f.edit(func() {
				f.fail["GetAtespaceAccessPolicy"] = []error{status.Error(codes.PermissionDenied, "lacks can_get_access_policy")}
			})
		}, Config: a, ExpectError: match("Cannot read substrate_atespace_access_policy team-a")},
		resource.TestStep{Config: a, PlanOnly: true},
	)
}

// Deleted by somebody else between the read and the delete, or recreated: the
// managed policy is gone.
func TestAtespaceAccessPolicy_deleteRace(t *testing.T) {
	for name, race := range map[string]func(*fakeAte){
		"deleted":   func(f *fakeAte) { delete(f.accessPolicies, "team-a") },
		"recreated": func(f *fakeAte) { stampCreate(f.accessPolicies["team-a"].Metadata) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAte(t)
			unitTest(t, f,
				resource.TestStep{Config: accessConfig(testBindings)},
				resource.TestStep{PreConfig: func() {
					f.before["DeleteAtespaceAccessPolicy"] = func() { f.edit(func() { race(f) }) }
				}, Config: atespaceConfig},
			)
		})
	}
}
