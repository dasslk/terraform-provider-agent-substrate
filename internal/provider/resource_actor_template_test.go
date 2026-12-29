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

const testSpec = `{
  containers = [{ name = "main", image = "example.com/workspace@sha256:0", wakeupProbe = { httpGet = { port = 80 } } }]
  resources  = { limits = { cpuMillicores = 500, memoryBytes = 536870912 } }
}`

func templateConfig(name, spec, extra string) string {
	return fmt.Sprintf(`
resource "substrate_actor_template" "t" {
  atespace  = "team-a"
  name      = %q
  spec_json = jsonencode(%s)
  %s
}
`, name, spec, extra)
}

const templateAddr = "substrate_actor_template.t"

func expectAction(addr string, a plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, a)}}
}

func newFakeWithAtespace(t *testing.T) *fakeAte {
	f := newFakeAte(t)
	f.addAtespace("team-a")
	return f
}

func TestActorTemplate(t *testing.T) {
	f := newFakeWithAtespace(t)
	unitTest(t, f,
		resource.TestStep{Config: templateConfig("v1", testSpec, "")},
		// The same content, written differently.
		resource.TestStep{Config: templateConfig("v1", `{
			resources  = { limits = { cpu_millicores = "500", memory_bytes = "536870912" } }
			containers = [{ image = "example.com/workspace@sha256:0", name = "main", wakeup_probe = { http_get = { port = 80, path = "/" } } }]
		}`, ""), PlanOnly: true},
		// An upgraded server returns more; the template is still the same one.
		resource.TestStep{PreConfig: func() { f.edit(func() { f.newDefaults = true }) },
			Config: templateConfig("v1", testSpec, ""), PlanOnly: true},
		resource.TestStep{Config: templateConfig("v1", testSpec, "wait_for_golden_snapshot = false"),
			ConfigPlanChecks: expectAction(templateAddr, plancheck.ResourceActionUpdate)},
		resource.TestStep{Config: templateConfig("v1", strings.Replace(testSpec, "500", "600", 1), ""),
			ConfigPlanChecks: expectAction(templateAddr, plancheck.ResourceActionDestroyBeforeCreate)},
		// The recommended pattern.
		resource.TestStep{Config: templateConfig("v2", testSpec, "lifecycle { create_before_destroy = true }"),
			ConfigPlanChecks: expectAction(templateAddr, plancheck.ResourceActionCreateBeforeDestroy)},
	)
	want := []string{"CreateActorTemplate", "DeleteActorTemplate", "CreateActorTemplate", "CreateActorTemplate", "DeleteActorTemplate", "DeleteActorTemplate"}
	if got := f.takeCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
}

// An imported spec has the server's defaults and numbers as strings in it, and
// must not plan a replacement.
func TestActorTemplate_import(t *testing.T) {
	f := newFakeWithAtespace(t)
	m := &ateapi.ResourceMetadata{Atespace: "team-a", Name: "v1"}
	stampCreate(m)
	spec, err := parseSpec(`{
		"containers": [{"name": "main", "image": "example.com/workspace@sha256:0", "wakeupProbe": {"httpGet": {"port": 80}}}],
		"resources": {"limits": {"cpuMillicores": 500, "memoryBytes": 536870912}}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	spec.Metadata, spec.Status = m, &ateapi.ActorTemplateStatus{}
	f.templates["team-a/v1"] = spec
	cfg := templateConfig("v1", testSpec, "")
	unitTest(t, f,
		resource.TestStep{Config: cfg + `
			import {
				to = substrate_actor_template.t
				id = "team-a/v1"
			}`, Check: resource.TestCheckResourceAttr(templateAddr, "uid", m.Uid)},
		resource.TestStep{Config: cfg, PlanOnly: true},
	)
	if got := f.takeCalls(); !slices.Equal(got, []string{"DeleteActorTemplate"}) {
		t.Errorf("calls %v, want only the final delete", got)
	}
}

func TestActorTemplate_invalidSpec(t *testing.T) {
	f := newFakeWithAtespace(t)
	unitTest(t, f,
		resource.TestStep{Config: templateConfig("v1", `{ contaners = [] }`, ""), PlanOnly: true, ExpectError: match(`unknown field "contaners"`)},
		resource.TestStep{Config: templateConfig("v1", `{ metadata = { name = "x" } }`, ""), PlanOnly: true, ExpectError: match("does not belong here")},
		resource.TestStep{Config: templateConfig("v1", `[]`, ""), PlanOnly: true, ExpectError: match("not a JSON object")},
		resource.TestStep{Config: templateConfig("v1", `null`, ""), PlanOnly: true, ExpectError: match("not a JSON object")},
		resource.TestStep{Config: templateConfig("v1", `{}`, ""), ExpectError: match("InvalidArgument: actor_template.containers: Required value")},
	)
}

func TestActorTemplate_goldenFailed(t *testing.T) {
	f := newFakeWithAtespace(t)
	f.golden = "fail"
	cfg := templateConfig("v1", testSpec, "lifecycle { create_before_destroy = true }")
	unitTest(t, f,
		resource.TestStep{Config: cfg, ExpectError: match("GoldenActorCrashed: golden actor crashed before its snapshot was taken The template was deleted again")},
		// The next run starts afresh, under the same name.
		resource.TestStep{PreConfig: func() {
			f.edit(func() {
				if len(f.templates) != 0 {
					t.Error("the failed template was left behind")
				}
				f.golden = ""
			})
		}, Config: cfg},
	)
}

func TestActorTemplate_goldenTimeout(t *testing.T) {
	f := newFakeWithAtespace(t)
	f.golden = "stuck"
	unitTest(t, f, resource.TestStep{
		Config:      templateConfig("v1", testSpec, `timeouts = { create = "200ms" }`),
		ExpectError: match("its state is SUSPENDED. It needs a free worker"),
	})
	if len(f.templates) != 0 {
		t.Error("the template was left behind")
	}
}

// The cleanup must not delete a template that somebody else created meanwhile.
func TestActorTemplate_goldenFailedReplaced(t *testing.T) {
	f := newFakeWithAtespace(t)
	f.golden = "fail"
	f.before["ListActors"] = func() {
		f.edit(func() { f.templates["team-a/v1"].Metadata.Uid = "00000000-0000-4000-8000-000000000000" })
	}
	unitTest(t, f, resource.TestStep{Config: templateConfig("v1", testSpec, ""), ExpectError: match("GoldenActorCrashed")})
	if f.templates["team-a/v1"] == nil {
		t.Error("another template was deleted")
	}
}

// If the cleanup fails, the template stays in the state and the error says so.
func TestActorTemplate_goldenCleanupFailed(t *testing.T) {
	f := newFakeWithAtespace(t)
	f.golden = "fail"
	f.fail["ListActors"] = []error{status.Error(codes.PermissionDenied, "lacks can_list_actors")}
	unitTest(t, f,
		resource.TestStep{Config: templateConfig("v1", testSpec, ""), ExpectError: match("could not be deleted again and stays in the state")},
		resource.TestStep{PreConfig: func() { f.edit(func() { f.golden = "" }) }, Config: templateConfig("v1", testSpec, ""),
			ConfigPlanChecks: expectAction(templateAddr, plancheck.ResourceActionDestroyBeforeCreate)},
	)
}

func TestActorTemplate_goldenDisabledOrNotAwaited(t *testing.T) {
	f := newFakeWithAtespace(t)
	f.golden = "stuck"
	disabled := strings.Replace(testSpec, "{", `{ snapshotConfig = { goldenSnapshotConfig = { mode = "GOLDEN_SNAPSHOT_MODE_DISABLED" } }`, 1)
	unitTest(t, f,
		resource.TestStep{Config: templateConfig("v1", disabled, "")},
		resource.TestStep{Config: templateConfig("v2", testSpec, "wait_for_golden_snapshot = false")},
	)
}

func TestActorTemplate_deleteInUse(t *testing.T) {
	f := newFakeWithAtespace(t)
	cfg := templateConfig("v1", testSpec, "")
	var a *ateapi.Actor
	destroy := func(pre func(), want string) resource.TestStep {
		return resource.TestStep{PreConfig: pre, Config: cfg, Destroy: true, ExpectError: match(want)}
	}
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		// In another atespace, on the second page.
		destroy(func() { f.addActor("another", "x", "other"); a = f.addActor("team-b", "user", "v1") },
			"These use it: team-b/user. Give them another template"),
		// Moved to another template, but still on the golden snapshot.
		destroy(func() {
			f.edit(func() {
				a.ActorTemplate.Name = "v2"
				a.Status.Snapshots = []*ateapi.Snapshot{{
					Owner:            ateapi.SnapshotOwner_SNAPSHOT_OWNER_TAG,
					ActorTemplateUid: f.templates["team-a/v1"].GetMetadata().GetUid(),
				}}
			})
		}, "still start from this one's golden snapshot: team-b/user"),
		destroy(func() {
			f.edit(func() { f.fail["ListActors"] = []error{status.Error(codes.PermissionDenied, "lacks can_list_actors")} })
		}, "this needs the global viewer role): PermissionDenied"),
		// Borrowing from a tag that somebody made does not matter.
		resource.TestStep{PreConfig: func() {
			f.edit(func() { a.SourceTag = &ateapi.ObjectRef{Atespace: "team-a", Name: "mine"} })
		}, Config: cfg, Destroy: true},
	)
	if len(f.templates) != 0 {
		t.Error("the template was not deleted")
	}
}

func TestActorTemplate_changedOutside(t *testing.T) {
	f := newFakeWithAtespace(t)
	cfg := templateConfig("v1", testSpec, "")
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		resource.TestStep{PreConfig: func() { f.edit(func() { delete(f.templates, "team-a/v1") }) }, Config: cfg,
			ConfigPlanChecks: expectAction(templateAddr, plancheck.ResourceActionCreate)},
		resource.TestStep{PreConfig: func() {
			f.edit(func() { f.templates["team-a/v1"].Metadata.Uid = "00000000-0000-4000-8000-000000000000" })
		}, Config: cfg, ExpectError: match("AlreadyExists")},
	)
	if f.templates["team-a/v1"] == nil {
		t.Error("another template was deleted")
	}
}
