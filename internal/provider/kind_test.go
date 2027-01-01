package provider

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	"github.com/dasslk/terraform-provider-agent-substrate/internal/client"
)

// TestKind creates, changes and deletes every resource on a real Substrate.
// The kind job in CI runs it; it needs the counter demo and the SUBSTRATE_
// variables. It is what checks the fake server used by all other tests.
func TestKind(t *testing.T) {
	if os.Getenv("TEST_KIND") == "" {
		t.Skip("TEST_KIND is not set")
	}
	c, err := client.New(client.Config{
		Endpoint: os.Getenv(envEndpoint), ServerName: os.Getenv(envServerName),
		CAFile: os.Getenv(envCAFile), TokenFile: os.Getenv(envTokenFile), UserAgent: "terraform-provider-agent-substrate-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	// The demo's image is in the cluster's own registry, under a digest.
	demo, err := getTemplate(ctx, c, &ateapi.ObjectRef{Atespace: "ate-demo-counter", Name: "counter"})
	if err != nil {
		t.Fatal(err)
	}
	image := demo.GetContainers()[0].GetImage()

	const id = "provider-test/counter"
	ref := &ateapi.ObjectRef{Atespace: "provider-test", Name: "counter"}
	config := func(version, mount, actor, rules string) string {
		return fmt.Sprintf(`
provider "substrate" {}

resource "substrate_atespace" "a" { name = "provider-test" }

resource "substrate_atespace_access_policy" "p" {
  atespace = substrate_atespace.a.name
  bindings = { viewer = ["user:provider-test-viewer"] }
}

resource "substrate_actor_template" "t" {
  atespace  = substrate_atespace.a.name
  name      = %[1]q
  spec_json = jsonencode({
    workerSelector = { matchLabels = { workload = "counter" } }
    containers = [{
      name         = "counter"
      image        = %[2]q
      command      = ["/ko-app/counter"]
      env          = [{ name = "VERSION", value = %[1]q }]
      wakeupProbe  = { httpGet = { path = "/readyz", port = 80 } }
      volumeMounts = [{ name = "data", mountPath = %[3]q }]
    }]
    resources = { limits = { cpuMillicores = 1000, memoryBytes = 536870912 } }
    volumes   = [{ name = "data", durableDir = {} }]
  })
  lifecycle { create_before_destroy = true }
}

resource "substrate_actor" "a" {
  atespace = substrate_atespace.a.name
  name     = "counter"
  template = substrate_actor_template.t.name
  %[4]s
}

resource "substrate_egress_policy" "p" {
  atespace   = substrate_actor.a.atespace
  actor      = substrate_actor.a.name
  rules_json = jsonencode(%[5]s)
}
`, version, image, mount, actor, rules)
	}
	const (
		rules     = `[{ http = { hostnames = ["b.example.com", "a.example.com"] } }, { tlsPassthrough = { hostnames = ["db.example.com"], ports = { numbers = [5432] } } }]`
		moreRules = `[{ https = { hostnames = ["a.example.com"] } }]`
		mount     = "/home/counter"
	)
	call := func(what string, f func() error) {
		t.Helper()
		if err := client.Retry(ctx, func(context.Context) error { return f() }); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	resume := func() {
		call("resume", func() error {
			_, err := c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: ref})
			return err
		})
	}
	openPolicy := func() {
		call("change the policy by hand", func() error {
			p, err := c.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: ref, Name: policyName})
			if err != nil {
				return err
			}
			p.Rules = append(p.Rules, &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{"*"}}})
			_, err = c.UpdateActorEgressPolicy(ctx, &ateapi.UpdateActorEgressPolicyRequest{Actor: ref, EgressPolicy: p})
			return err
		})
	}
	accessAtespace := &ateapi.ObjectRef{Name: "provider-test"}
	getAccessPolicy := func() (*ateapi.AccessPolicy, error) {
		return c.GetAtespaceAccessPolicy(ctx, &ateapi.GetAtespaceAccessPolicyRequest{Atespace: accessAtespace, Name: policyName})
	}
	addViewer := func() {
		call("change the access policy by hand", func() error {
			p, err := getAccessPolicy()
			if err != nil {
				return err
			}
			p.Bindings[0].Members = append(p.Bindings[0].Members, "user:provider-test-intruder")
			_, err = c.UpdateAtespaceAccessPolicy(ctx, &ateapi.UpdateAtespaceAccessPolicyRequest{Atespace: accessAtespace, AccessPolicy: p})
			return err
		})
	}
	viewerCount := func(want int) resource.TestCheckFunc {
		return check(func() error {
			p, err := getAccessPolicy()
			if err == nil && (len(p.GetBindings()) != 1 || len(p.GetBindings()[0].GetMembers()) != want) {
				err = fmt.Errorf("the access policy has bindings %v, want %d viewers", p.GetBindings(), want)
			}
			return err
		})
	}
	ruleCount := func(want int) resource.TestCheckFunc {
		return check(func() error {
			p, err := c.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: ref, Name: policyName})
			if err == nil && len(p.GetRules()) != want {
				err = fmt.Errorf("the policy has %d rules, want %d", len(p.GetRules()), want)
			}
			return err
		})
	}
	imported := func(addr, id string, ignore ...string) resource.TestStep {
		return resource.TestStep{ResourceName: addr, ImportState: true, ImportStateId: id, ImportStateVerify: true,
			ImportStateVerifyIdentifierAttribute: "uid", ImportStateVerifyIgnore: ignore}
	}

	first := config("v1", mount, "", rules)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			_, err := c.GetAtespace(ctx, &ateapi.GetAtespaceRequest{Atespace: &ateapi.ObjectRef{Name: "provider-test"}})
			if err == nil {
				return fmt.Errorf("the atespace still exists")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: first, Check: resource.TestCheckResourceAttr("substrate_actor.a", "state", "SUSPENDED")},
			// An actor that runs is no difference.
			{PreConfig: resume, Config: first, ConfigPlanChecks: expectAction("substrate_actor.a", plancheck.ResourceActionNoop)},
			imported("substrate_atespace.a", "provider-test"),
			imported("substrate_actor_template.t", "provider-test/v1", "spec_json"),
			imported("substrate_actor.a", id),
			imported("substrate_egress_policy.p", id, "rules_json"),
			imported("substrate_atespace_access_policy.p", "provider-test"),
			{PreConfig: openPolicy, Config: first, Check: ruleCount(2)},
			{PreConfig: addViewer, Config: first, Check: viewerCount(1)},
			{Config: config("v1", mount, `worker_selector = { workload = "counter" }`, moreRules), Check: ruleCount(1)},
			// Another template: refused, impossible, and allowed.
			{Config: config("v2", mount, "", moreRules), ExpectError: match("is not allowed")},
			{Config: config("v2-moved", "/elsewhere", `allow_template_change_to = "v2-moved"`, moreRules), ExpectError: match("the volumeMounts of container")},
			{Config: config("v2", mount, `allow_template_change_to = "v2"`, moreRules),
				Check: resource.TestCheckResourceAttr("substrate_actor.a", "state", "SUSPENDED")},
			// It starts from the new template.
			{PreConfig: resume, Config: config("v2", mount, "", moreRules), Check: resource.TestCheckResourceAttr("substrate_actor.a", "template", "v2")},
			{Config: config("v2", mount, "", moreRules), Destroy: true, ExpectError: regexp.MustCompile("protected from deletion")},
			{Config: config("v2", mount, "deletion_protection = false", moreRules)},
		},
	})
}
