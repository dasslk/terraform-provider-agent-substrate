package provider

import (
	"fmt"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	actorAddr = "substrate_actor.a"
	actorID   = "team-a/workspace"

	running    = ateapi.ActorState_ACTOR_STATE_RUNNING
	suspended  = ateapi.ActorState_ACTOR_STATE_SUSPENDED
	crashed    = ateapi.ActorState_ACTOR_STATE_CRASHED
	resuming   = ateapi.ActorState_ACTOR_STATE_RESUMING
	suspending = ateapi.ActorState_ACTOR_STATE_SUSPENDING
)

// actorConfig is an unprotected actor, so that the test can clean up.
func actorConfig(template, extra string) string {
	return protectedActorConfig("workspace", template, "deletion_protection = false\n"+extra)
}

func protectedActorConfig(name, template, extra string) string {
	return fmt.Sprintf(`
resource "substrate_actor" "a" {
  atespace = "team-a"
  name     = %q
  template = %q
  %s
}
`, name, template, extra)
}

func newFakeWithTemplates(t *testing.T) *fakeAte {
	f := newFakeWithAtespace(t)
	f.addTemplate("team-a", "v1", "data")
	f.addTemplate("team-a", "v2", "data")
	f.addTemplate("team-a", "v3", "data")
	return f
}

func wantCalls(t *testing.T, f *fakeAte, want ...string) {
	t.Helper()
	if got := f.takeCalls(); !slices.Equal(got, want) {
		t.Errorf("calls %v, want %v", got, want)
	}
}

func TestActor(t *testing.T) {
	f := newFakeWithTemplates(t)
	cfg := actorConfig("v1", "")
	selected := actorConfig("v1", `worker_selector = { pool = "large" }`)
	selector := func(want map[string]string) resource.TestCheckFunc {
		return check(func() error {
			if got := f.actors[actorID].GetWorkerSelector(); !proto.Equal(got, selectorOf(want)) {
				return fmt.Errorf("worker selector %v, want %v", got, want)
			}
			return nil
		})
	}
	state := func(s ateapi.ActorState) func() { return func() { f.setState(actorID, s) } }
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", `worker_selector = {}`), PlanOnly: true, ExpectError: match("at least 1")},
		resource.TestStep{Config: cfg, Check: resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(actorAddr, "state", "SUSPENDED"),
			resource.TestCheckResourceAttr(actorAddr, "template_atespace", "team-a"))},
		// A change of its state is not drift.
		resource.TestStep{PreConfig: state(running), Config: cfg, PlanOnly: true},
		resource.TestStep{PreConfig: state(crashed), Config: cfg, PlanOnly: true},
		resource.TestStep{PreConfig: state(running), Config: cfg, ConfigPlanChecks: expectAction(actorAddr, plancheck.ResourceActionNoop)},
		resource.TestStep{ResourceName: actorAddr, ImportState: true, ImportStateId: actorID, ImportStateVerify: true,
			ImportStateVerifyIdentifierAttribute: "name", ImportStateVerifyIgnore: []string{"deletion_protection"}},
		// The selector changes in place while the actor runs. The source tag,
		// which the provider does not manage, is kept.
		resource.TestStep{PreConfig: func() {
			f.edit(func() { f.actors[actorID].SourceTag = &ateapi.ObjectRef{Atespace: "team-a", Name: "tag"} })
		}, Config: selected, ConfigPlanChecks: expectAction(actorAddr, plancheck.ResourceActionUpdate),
			Check: resource.ComposeAggregateTestCheckFunc(selector(map[string]string{"pool": "large"}),
				resource.TestCheckResourceAttr(actorAddr, "state", "RUNNING"))},
		// Changed by hand, and undone.
		resource.TestStep{PreConfig: func() {
			f.edit(func() { f.actors[actorID].WorkerSelector.MatchLabels["pool"] = "small" })
		}, Config: selected, Check: selector(map[string]string{"pool": "large"})},
		resource.TestStep{Config: cfg, Check: selector(nil)},
	)
	wantCalls(t, f, "CreateActor", "UpdateActor", "UpdateActor", "UpdateActor", "DeleteActor")
}

func selectorOf(labels map[string]string) *ateapi.Selector {
	if labels == nil {
		return nil
	}
	return &ateapi.Selector{MatchLabels: labels}
}

func TestActor_missingTemplate(t *testing.T) {
	f := newFakeWithAtespace(t)
	unitTest(t, f, resource.TestStep{Config: actorConfig("v1", ""),
		ExpectError: match("FailedPrecondition: ActorTemplate team-a/v1 not found")})
}

func TestActor_templateChange(t *testing.T) {
	f := newFakeWithTemplates(t)
	refused := match(`changing the template from team-a/v1 to team-a/v2 is not allowed. Lost would be: the actor's memory`)
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", "")},
		// Suspended or running, it needs a permission that names the template.
		resource.TestStep{Config: actorConfig("v2", ""), PlanOnly: true, ExpectError: refused},
		resource.TestStep{PreConfig: func() { f.setState(actorID, running) },
			Config: actorConfig("v2", ""), PlanOnly: true, ExpectError: refused},
		resource.TestStep{Config: actorConfig("v2", `allow_template_change_to = "v3"`), PlanOnly: true, ExpectError: refused},
		resource.TestStep{PreConfig: func() { wantCalls(t, f, "CreateActor") },
			Config: actorConfig("v2", `allow_template_change_to = "v2"`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(actorAddr, "template", "v2"),
				resource.TestCheckResourceAttr(actorAddr, "state", "SUSPENDED"))},
		// It stays set, and does not allow the next change.
		resource.TestStep{PreConfig: func() { wantCalls(t, f, "SuspendActor", "UpdateActor") },
			Config: actorConfig("v3", `allow_template_change_to = "v2"`), PlanOnly: true, ExpectError: match("team-a/v2 to team-a/v3 is not allowed")},
		// Suspended already.
		resource.TestStep{Config: actorConfig("v3", `allow_template_change_to = "v3"`)},
		// Undoing a change by hand loses data as well.
		resource.TestStep{PreConfig: func() {
			wantCalls(t, f, "UpdateActor")
			f.edit(func() { f.actors[actorID].ActorTemplate.Name = "v1" })
		}, Config: actorConfig("v3", ""), ExpectError: match("team-a/v1 to team-a/v3 is not allowed")},
		resource.TestStep{Config: actorConfig("v1", "")},
	)
	if f.suspendMode != ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS {
		t.Errorf("suspended with %v", f.suspendMode)
	}
}

// A template of the same name in another atespace is another template.
func TestActor_templateAtespace(t *testing.T) {
	f := newFakeWithTemplates(t)
	f.addAtespace("shared")
	f.addTemplate("shared", "v1", "data")
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", `allow_template_change_to = "v1"`)},
		resource.TestStep{Config: actorConfig("v1", `
			allow_template_change_to = "v1"
			template_atespace        = "shared"`), PlanOnly: true, ExpectError: match(`set allow_template_change_to = "shared/v1"`)},
		resource.TestStep{Config: actorConfig("v1", `
			allow_template_change_to = "shared/v1"
			template_atespace        = "shared"`)},
		// Removing the argument means the actor's own atespace again.
		resource.TestStep{Config: actorConfig("v1", ""), PlanOnly: true, ExpectError: match("from shared/v1 to team-a/v1 is not allowed")},
	)
}

func TestActor_templateChangeCrashed(t *testing.T) {
	f := newFakeWithTemplates(t)
	next := actorConfig("v2", `allow_template_change_to = "v2"`)
	manual := match("kubectl ate revert actor workspace -a team-a")
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", "")},
		resource.TestStep{PreConfig: func() { f.setState(actorID, crashed) }, Config: next, ExpectError: manual},
		// It crashes between the plan and the apply.
		resource.TestStep{PreConfig: func() {
			f.setState(actorID, running)
			f.edit(func() { f.fail["SuspendActor"] = []error{status.Error(codes.Aborted, "crashed")} })
			f.before["SuspendActor"] = func() { f.setState(actorID, crashed) }
		}, Config: next, ExpectError: manual},
	)
	wantCalls(t, f, "CreateActor", "SuspendActor", "DeleteActor")
}

func TestActor_templateVolumes(t *testing.T) {
	f := newFakeWithTemplates(t)
	f.addTemplate("team-a", "other-volumes", "data", "more")
	f.addTemplate("team-a", "other-mounts", "data")
	f.templates["team-a/other-mounts"].Containers[0].VolumeMounts[0].MountPath = "/elsewhere"
	f.addTemplate("team-a", "other-location", "data")
	f.templates["team-a/other-location"].SnapshotConfig = &ateapi.SnapshotConfig{StorageLocation: "gs://example/a"}
	change := func(to, want string) resource.TestStep {
		return resource.TestStep{Config: actorConfig(to, fmt.Sprintf("allow_template_change_to = %q", to)), PlanOnly: true, ExpectError: match(want)}
	}
	sameRun := `
resource "substrate_actor_template" "t" {
  atespace  = "team-a"
  name      = "same-run"
  spec_json = jsonencode({ containers = [{ name = "main", image = "example.com/a@sha256:0" }] })
}
` + actorConfig("same-run", `
  allow_template_change_to = "same-run"
  depends_on               = [substrate_actor_template.t]`)
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", "")},
		resource.TestStep{PreConfig: func() { f.setState(actorID, running) }, Config: actorConfig("v1", "")},
		change("other-volumes", "the volumes of the new template differ"),
		change("other-mounts", `the volumeMounts of container "main" in the new template differ`),
		change("other-location", "the snapshotConfig.storageLocation of the new template differs"),
		// A template made in the same run can only be checked in the apply.
		resource.TestStep{Config: sameRun, ExpectError: match("the volumes of the new template differ")},
		resource.TestStep{Config: actorConfig("missing", `allow_template_change_to = "missing"`),
			ExpectError: match("reading the new template team-a/missing: NotFound")},
	)
	if slices.Contains(f.takeCalls(), "SuspendActor") {
		t.Error("the actor was suspended for a change that cannot work")
	}
}

// The pattern from the documentation: a new template and the actor in one run.
func TestActor_withTemplate(t *testing.T) {
	f := newFakeWithAtespace(t)
	cfg := func(name string) string {
		return templateConfig(name, testSpec, "lifecycle { create_before_destroy = true }") +
			actorConfig(name, "allow_template_change_to = substrate_actor_template.t.name\ndepends_on = [substrate_actor_template.t]")
	}
	unitTest(t, f,
		resource.TestStep{Config: cfg("v1")},
		resource.TestStep{PreConfig: func() { f.setState(actorID, running) }, Config: cfg("v2")},
		// Never started since, so nothing was suspended and the golden snapshot
		// of v2 is not in use.
		resource.TestStep{Config: cfg("v3")},
	)
	wantCalls(t, f, "CreateActorTemplate", "CreateActor",
		"CreateActorTemplate", "SuspendActor", "UpdateActor", "DeleteActorTemplate",
		"CreateActorTemplate", "UpdateActor", "DeleteActorTemplate",
		"DeleteActor", "DeleteActorTemplate")
}

func TestActor_conflicts(t *testing.T) {
	f := newFakeWithTemplates(t)
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", "")},
		// Somebody else writes between the read and the update.
		resource.TestStep{PreConfig: func() {
			f.before["UpdateActor"] = func() { f.setState(actorID, running) }
		}, Config: actorConfig("v1", `worker_selector = { pool = "large" }`)},
		// A request resumes the actor between the suspend and the update.
		resource.TestStep{PreConfig: func() {
			wantCalls(t, f, "CreateActor", "UpdateActor", "UpdateActor")
			f.before["UpdateActor"] = func() { f.setState(actorID, running) }
		}, Config: actorConfig("v2", `allow_template_change_to = "v2"`)},
		// It is just being resumed. The provider waits for that.
		resource.TestStep{PreConfig: func() {
			wantCalls(t, f, "SuspendActor", "UpdateActor", "SuspendActor", "UpdateActor")
			f.setState(actorID, resuming)
			f.before["GetActorTemplate"] = func() {
				f.before["GetActorTemplate"] = func() { f.setState(actorID, running) }
			}
		}, Config: actorConfig("v3", `allow_template_change_to = "v3"`)},
		// A suspend that was broken off is finished.
		resource.TestStep{PreConfig: func() {
			wantCalls(t, f, "SuspendActor", "UpdateActor")
			f.setState(actorID, suspending)
		}, Config: actorConfig("v1", `allow_template_change_to = "v1"`)},
		// Out of time.
		resource.TestStep{PreConfig: func() {
			wantCalls(t, f, "SuspendActor", "UpdateActor")
			f.setState(actorID, resuming)
		}, Config: actorConfig("v2", `
			allow_template_change_to = "v2"
			timeouts                 = { update = "200ms" }`), ExpectError: match("Cannot update substrate_actor team-a/workspace")},
		// The update fails for good after the suspend.
		resource.TestStep{PreConfig: func() {
			f.setState(actorID, running)
			f.edit(func() { f.fail["UpdateActor"] = []error{status.Error(codes.PermissionDenied, "lacks can_update")} })
		}, Config: actorConfig("v2", `allow_template_change_to = "v2"`),
			ExpectError: match("PermissionDenied: lacks can_update The provider has suspended the actor")},
	)
}

func TestActor_recreatedOutside(t *testing.T) {
	f := newFakeWithTemplates(t)
	const other = "00000000-0000-4000-8000-000000000000"
	recreate := func() { f.edit(func() { f.actors[actorID].Metadata.Uid = other }) }
	unitTest(t, f,
		resource.TestStep{Config: actorConfig("v1", "")},
		// During an update: never written to the new one.
		resource.TestStep{PreConfig: func() { f.before["UpdateActor"] = recreate },
			Config: actorConfig("v1", `worker_selector = { pool = "large" }`), ExpectError: match("created another one under its name")},
		// Before a run: not adopted.
		resource.TestStep{Config: actorConfig("v1", ""), ExpectError: match("AlreadyExists: Actor team-a/workspace already exists")},
	)
	if a := f.actors[actorID]; a.GetMetadata().GetUid() != other || a.GetWorkerSelector() != nil {
		t.Errorf("the other actor was changed or deleted: %v", a)
	}
}

func TestActor_deletionProtection(t *testing.T) {
	f := newFakeWithTemplates(t)
	protected := protectedActorConfig("workspace", "v1", "")
	refused := match("substrate_actor team-a/workspace is protected from deletion")
	trigger := func(v string) string {
		return fmt.Sprintf(`
resource "terraform_data" "trigger" { input = %q }
`, v) + protectedActorConfig("workspace", "v1", "lifecycle { replace_triggered_by = [terraform_data.trigger] }")
	}
	unitTest(t, f,
		resource.TestStep{Config: trigger("a")},
		resource.TestStep{Config: protected, Destroy: true, ExpectError: refused},
		resource.TestStep{Config: protectedActorConfig("renamed", "v1", ""), PlanOnly: true, ExpectError: refused},
		// Allowing it has to be applied first.
		resource.TestStep{Config: protectedActorConfig("renamed", "v1", "deletion_protection = false"), PlanOnly: true, ExpectError: refused},
		// Removed from the configuration.
		resource.TestStep{Config: `resource "terraform_data" "x" {}`, ExpectError: refused},
		// A replacement that the provider cannot see in the plan.
		resource.TestStep{Config: trigger("b"), ExpectError: refused},
		resource.TestStep{PreConfig: func() { wantCalls(t, f, "CreateActor") }, Config: actorConfig("v1", "")},
		resource.TestStep{Config: protectedActorConfig("renamed", "v1", "deletion_protection = false"),
			ConfigPlanChecks: expectAction(actorAddr, plancheck.ResourceActionDestroyBeforeCreate)},
	)
	wantCalls(t, f, "DeleteActor", "CreateActor", "DeleteActor")
}
