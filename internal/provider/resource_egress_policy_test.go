package provider

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	policyAddr = "substrate_egress_policy.p"

	testRules = `[
  { https = {
      hostnames = ["api.example.com", "*.example.org"]
      effects = { replaceHeaders = [
        { header = "Authorization", prefix = "Bearer ", credentialUri = "ate-secret://k8s.io/example/team-a/token/value" },
        { header = "X-Api-Key", tokenExchange = {
            tokenUrl = "https://login.example.com/token", subjectActorJwt = { audiences = ["x", "y"], expirationSeconds = 900 }
            scopes = ["read", "write"], audiences = ["a", "b"], resources = ["https://a.example.com", "https://b.example.com"]
            additionalParameters = [{ key = "x", value = "1" }, { key = "x", value = "2" }]
        } },
      ] }
  } },
  { http = { hostnames = ["plain.example.com"], ports = { numbers = [80, 8080] } } },
  { tlsPassthrough = { hostnames = ["db.example.com"] } },
]`
)

func policyConfig(rules, extra string) string {
	return fmt.Sprintf(`
resource "substrate_egress_policy" "p" {
  atespace   = "team-a"
  actor      = "workspace"
  rules_json = jsonencode(%s)
  %s
}
`, rules, extra)
}

func newFakeWithActor(t *testing.T) *fakeAte {
	f := newFakeWithTemplates(t)
	f.addActor("team-a", "workspace", "v1")
	return f
}

// wantRules compares the rules on the server with testRules or others.
func wantRules(f *fakeAte, rulesJSON string) resource.TestCheckFunc {
	return check(func() error {
		want, err := parseRules(rulesJSON)
		if err != nil {
			return err
		}
		if have := f.policies[actorID]; !samePolicy(have, &ateapi.EgressPolicy{Rules: want}) {
			return fmt.Errorf("policy is %v, want %v", have, want)
		}
		return nil
	})
}

func TestEgressPolicy(t *testing.T) {
	f := newFakeWithActor(t)
	cfg := policyConfig(testRules, "")
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		// The same rules in another order, with other names, numbers as strings
		// and the default ports written out.
		resource.TestStep{Config: policyConfig(`[
			{ tls_passthrough = { hostnames = ["db.example.com"] } },
			{ http = { ports = { numbers = ["8080", "80"] }, hostnames = ["plain.example.com"] } },
			{ https = {
				ports = { numbers = [443] }
				hostnames = ["*.example.org", "api.example.com"]
				effects = { replace_headers = [
					{ header = "X-Api-Key", token_exchange = {
						token_url = "https://login.example.com/token", subject_actor_jwt = { audiences = ["y", "x"], expiration_seconds = "900" }
						scopes = ["write", "read"], audiences = ["b", "a"], resources = ["https://b.example.com", "https://a.example.com"]
						additional_parameters = [{ key = "x", value = "1" }, { key = "x", value = "2" }]
					} },
					{ header = "Authorization", prefix = "Bearer ", credential_uri = "ate-secret://k8s.io/example/team-a/token/value" },
				] }
			} },
		]`, ""), PlanOnly: true},
		resource.TestStep{PreConfig: func() { f.edit(func() { slices.Reverse(f.policies[actorID].Rules) }) }, Config: cfg, PlanOnly: true},
		resource.TestStep{ResourceName: policyAddr, ImportState: true, ImportStateId: actorID,
			ImportStateVerify: true, ImportStateVerifyIdentifierAttribute: "actor", ImportStateVerifyIgnore: []string{"rules_json"}},
		resource.TestStep{Config: policyConfig(`[]`, ""), ConfigPlanChecks: expectAction(policyAddr, plancheck.ResourceActionUpdate),
			Check: wantRules(f, `[]`)},
	)
	wantCalls(t, f, "CreateActorEgressPolicy", "UpdateActorEgressPolicy", "DeleteActorEgressPolicy")
}

func TestEgressPolicy_import(t *testing.T) {
	f := newFakeWithActor(t)
	m := &ateapi.ResourceMetadata{Atespace: "team-a", Name: "default"}
	stampCreate(m)
	f.policies[actorID] = &ateapi.EgressPolicy{Metadata: m, Rules: []*ateapi.EgressRule{
		{Https: &ateapi.HttpsRule{Hostnames: []string{"b.example.com", "a.example.com"}}},
	}}
	cfg := policyConfig(`[{ https = { hostnames = ["a.example.com", "b.example.com"] } }]`, "")
	unitTest(t, f,
		resource.TestStep{Config: cfg, ExpectError: match("import it: tofu import substrate_egress_policy.<name> team-a/workspace")},
		resource.TestStep{Config: cfg + `
			import {
				to = substrate_egress_policy.p
				id = "team-a/workspace"
			}`},
		resource.TestStep{Config: cfg, PlanOnly: true},
	)
	wantCalls(t, f, "CreateActorEgressPolicy", "DeleteActorEgressPolicy")
}

func TestEgressPolicy_invalid(t *testing.T) {
	f := newFakeWithActor(t)
	for rules, want := range map[string]string{
		`[{ http = { hostname = ["a.example.com"] } }]`: `unknown field "hostname"`,
		`{ rules = [] }`: "not a JSON list",
		`null`:           "not a JSON list: null",
		`[null]`:         "rule 0",
	} {
		t.Run(want, func(t *testing.T) {
			unitTest(t, f, resource.TestStep{Config: policyConfig(rules, ""), PlanOnly: true, ExpectError: match(want)})
		})
	}
	t.Run("server", func(t *testing.T) {
		unitTest(t, f, resource.TestStep{Config: policyConfig(`[{}]`, ""),
			ExpectError: match("InvalidArgument: egress_policy.rules: must specify one of")})
	})
}

// Every kind of change by hand is found and undone.
func TestEgressPolicy_drift(t *testing.T) {
	const want = `[
			{"https": {"hostnames": ["api.example.com", "*.example.org"], "effects": {"replaceHeaders": [
				{"header": "Authorization", "prefix": "Bearer ", "credentialUri": "ate-secret://k8s.io/example/team-a/token/value"},
				{"header": "X-Api-Key", "tokenExchange": {
					"tokenUrl": "https://login.example.com/token", "subjectActorJwt": {"audiences": ["x", "y"], "expirationSeconds": "900"},
					"scopes": ["read", "write"], "audiences": ["a", "b"], "resources": ["https://a.example.com", "https://b.example.com"],
					"additionalParameters": [{"key": "x", "value": "1"}, {"key": "x", "value": "2"}]}}]}}},
			{"http": {"hostnames": ["plain.example.com"], "ports": {"numbers": [80, 8080]}}},
			{"tlsPassthrough": {"hostnames": ["db.example.com"]}}]` // testRules as JSON
	https := func(p *ateapi.EgressPolicy) *ateapi.HttpsRule { return p.Rules[0].Https }
	exchange := func(p *ateapi.EgressPolicy) *ateapi.TokenExchangeSource {
		return https(p).Effects.ReplaceHeaders[1].TokenExchange
	}
	for name, change := range map[string]func(*ateapi.EgressPolicy){
		"rule added": func(p *ateapi.EgressPolicy) {
			p.Rules = append(p.Rules, &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{"*"}}})
		},
		"rule removed": func(p *ateapi.EgressPolicy) { p.Rules = p.Rules[1:] },
		"all removed":  func(p *ateapi.EgressPolicy) { p.Rules = nil },
		"host added":   func(p *ateapi.EgressPolicy) { https(p).Hostnames = append(https(p).Hostnames, "*") },
		"host removed": func(p *ateapi.EgressPolicy) { https(p).Hostnames = https(p).Hostnames[1:] },
		"host changed": func(p *ateapi.EgressPolicy) { https(p).Hostnames[0] = "evil.example.com" },
		"port added": func(p *ateapi.EgressPolicy) {
			p.Rules[1].Http.Ports.Numbers = append(p.Rules[1].Http.Ports.Numbers, 22)
		},
		"all ports": func(p *ateapi.EgressPolicy) { https(p).Ports = &ateapi.Ports{All: &ateapi.AllPorts{}} },
		"protocol changed": func(p *ateapi.EgressPolicy) {
			p.Rules[2] = &ateapi.EgressRule{Https: &ateapi.HttpsRule{Hostnames: []string{"db.example.com"}}}
		},
		"effects removed": func(p *ateapi.EgressPolicy) { https(p).Effects = nil },
		"credential changed": func(p *ateapi.EgressPolicy) {
			https(p).Effects.ReplaceHeaders[0].CredentialUri = "ate-secret://k8s.io/example/team-b/token/value"
		},
		"scope added":          func(p *ateapi.EgressPolicy) { exchange(p).Scopes = append(exchange(p).Scopes, "admin") },
		"parameters reordered": func(p *ateapi.EgressPolicy) { slices.Reverse(exchange(p).AdditionalParameters) },
		"unknown field":        func(p *ateapi.EgressPolicy) { addUnknownField(p.Rules[1]) },
		"unknown policy field": func(p *ateapi.EgressPolicy) {
			r := &ateapi.EgressRule{}
			addUnknownField(r)
			p.ProtoReflect().SetUnknown(r.ProtoReflect().GetUnknown())
		},
		"recreated": func(p *ateapi.EgressPolicy) {
			stampCreate(p.Metadata)
			p.Rules = []*ateapi.EgressRule{{Https: &ateapi.HttpsRule{Hostnames: []string{"*"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWithActor(t)
			cfg := policyConfig(testRules, "")
			unitTest(t, f,
				resource.TestStep{Config: cfg},
				resource.TestStep{PreConfig: func() { f.edit(func() { change(f.policies[actorID]) }) }, Config: cfg,
					ConfigPlanChecks: expectAction(policyAddr, plancheck.ResourceActionUpdate), Check: wantRules(f, want)},
			)
			wantCalls(t, f, "CreateActorEgressPolicy", "UpdateActorEgressPolicy", "DeleteActorEgressPolicy")
		})
	}
}

func TestEgressPolicy_deletedOutside(t *testing.T) {
	f := newFakeWithActor(t)
	cfg := policyConfig(testRules, "")
	create := expectAction(policyAddr, plancheck.ResourceActionCreate)
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		resource.TestStep{PreConfig: func() { f.edit(func() { delete(f.policies, actorID) }) }, Config: cfg, ConfigPlanChecks: create},
		// The actor was recreated, and its policy went with it.
		resource.TestStep{PreConfig: func() {
			f.edit(func() { delete(f.policies, actorID) })
			f.addActor("team-a", "workspace", "v1")
		}, Config: cfg, ConfigPlanChecks: create},
		// Recreated with the same rules: nothing to do.
		resource.TestStep{PreConfig: func() { f.edit(func() { stampCreate(f.policies[actorID].Metadata) }) }, Config: cfg,
			ConfigPlanChecks: expectAction(policyAddr, plancheck.ResourceActionNoop)},
	)
	if len(f.policies) != 0 {
		t.Error("the recreated policy was not deleted")
	}
}

// Defaults that an upgraded server adds settle after one apply.
func TestEgressPolicy_newDefaults(t *testing.T) {
	f := newFakeWithActor(t)
	cfg := policyConfig(testRules, "")
	unitTest(t, f,
		resource.TestStep{Config: cfg},
		resource.TestStep{PreConfig: func() { f.edit(func() { f.newDefaults = true }) }, Config: cfg,
			ConfigPlanChecks: expectAction(policyAddr, plancheck.ResourceActionUpdate)}, // and the plan after it is empty
		resource.TestStep{Config: cfg, PlanOnly: true},
		// A change by hand is still found, and the defaults still settle.
		resource.TestStep{PreConfig: func() { f.edit(func() { f.policies[actorID].Rules = f.policies[actorID].Rules[1:] }) }, Config: cfg,
			ConfigPlanChecks: expectAction(policyAddr, plancheck.ResourceActionUpdate)},
	)
	wantCalls(t, f, "CreateActorEgressPolicy", "UpdateActorEgressPolicy", "UpdateActorEgressPolicy", "DeleteActorEgressPolicy")
}

// A change by hand that got into the state and was undone by hand must not
// hide that the configuration now asks for something else.
func TestEgressPolicy_driftUndone(t *testing.T) {
	f := newFakeWithActor(t)
	narrow, wide := `[{ https = { hostnames = ["a.example.com"] } }]`, `[{ https = { hostnames = ["*"] } }]`
	host := func(h string) func() {
		return func() { f.edit(func() { f.policies[actorID].Rules[0].Https.Hostnames[0] = h }) }
	}
	unitTest(t, f,
		resource.TestStep{Config: policyConfig(narrow, "")},
		resource.TestStep{PreConfig: host("*"), RefreshState: true, ExpectNonEmptyPlan: true},
		resource.TestStep{PreConfig: host("a.example.com"), Config: policyConfig(wide, ""),
			ConfigPlanChecks: expectAction(policyAddr, plancheck.ResourceActionUpdate),
			Check:            wantRules(f, `[{"https": {"hostnames": ["*"]}}]`)},
	)
}

func TestEgressPolicy_conflicts(t *testing.T) {
	f := newFakeWithActor(t)
	a, b := policyConfig(`[{ https = { hostnames = ["a.example.com"] } }]`, ""), policyConfig(`[{ https = { hostnames = ["b.example.com"] } }]`, "")
	unitTest(t, f,
		resource.TestStep{Config: a},
		// Changed, and even recreated, between the read and the update.
		resource.TestStep{PreConfig: func() {
			f.before["UpdateActorEgressPolicy"] = func() {
				f.edit(func() {
					stampUpdate(f.policies[actorID].Metadata)
					f.policies[actorID].Rules = nil
				})
				f.before["UpdateActorEgressPolicy"] = func() { f.edit(func() { stampCreate(f.policies[actorID].Metadata) }) }
			}
		}, Config: b, Check: wantRules(f, `[{"https": {"hostnames": ["b.example.com"]}}]`)},
		resource.TestStep{PreConfig: func() {
			f.before["UpdateActorEgressPolicy"] = func() { f.edit(func() { delete(f.policies, actorID) }) }
		}, Config: a, ExpectError: match("NotFound: EgressPolicy not found")},
		resource.TestStep{Config: a},
		resource.TestStep{PreConfig: func() {
			f.edit(func() {
				f.fail["GetActorEgressPolicy"] = []error{status.Error(codes.PermissionDenied, "lacks can_get")}
			})
		}, Config: a, ExpectError: match("Cannot read substrate_egress_policy team-a/workspace")},
	)
	wantCalls(t, f, "CreateActorEgressPolicy", "UpdateActorEgressPolicy", "UpdateActorEgressPolicy", "UpdateActorEgressPolicy",
		"UpdateActorEgressPolicy", "CreateActorEgressPolicy", "DeleteActorEgressPolicy")
}

// The recommended setup: the policy has a configuration and state of its own.
// A refused template change in the actor's does not stop its repair.
func TestEgressPolicy_separateState(t *testing.T) {
	f := newFakeWithTemplates(t)
	policy := func(steps ...resource.TestStep) func() {
		return func() {
			for i := range steps {
				steps[i].Config = f.providerBlock() + policyConfig(`[{ https = { hostnames = ["a.example.com"] } }]`, "")
			}
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testProviderFactories, Steps: steps})
		}
	}
	missing := resource.TestStep{ExpectError: match("FailedPrecondition: parent Actor does not exist The actor team-a/workspace must exist before its policy")}
	refused := resource.TestStep{Config: actorConfig("v2", ""), ExpectError: match("is not allowed")}
	again := refused
	again.PreConfig = policy(
		resource.TestStep{},
		resource.TestStep{PreConfig: func() { f.edit(func() { f.policies[actorID].Rules[0].Https.Hostnames[0] = "*" }) },
			Check: wantRules(f, `[{"https": {"hostnames": ["a.example.com"]}}]`)},
	)
	first := resource.TestStep{Config: actorConfig("v1", ""), PreConfig: policy(missing)}
	unitTest(t, f, first, refused, again)
}

// In a shared configuration, replace_triggered_by restores the policy of a
// replaced actor in the same run.
func TestEgressPolicy_sharedState(t *testing.T) {
	f := newFakeWithTemplates(t)
	cfg := func(trigger string) string {
		return fmt.Sprintf(`
resource "terraform_data" "trigger" { input = %q }
`, trigger) + actorConfig("v1", "lifecycle { replace_triggered_by = [terraform_data.trigger] }") +
			policyConfig(testRules, `lifecycle { replace_triggered_by = [substrate_actor.a.uid] }
			depends_on = [substrate_actor.a]`)
	}
	unitTest(t, f,
		resource.TestStep{Config: cfg("a")},
		resource.TestStep{Config: cfg("b"), Check: check(func() error {
			if f.policies[actorID] == nil {
				return fmt.Errorf("the new actor has no policy")
			}
			return nil
		})},
	)
}

func TestRulesJSON(t *testing.T) {
	p := &ateapi.EgressPolicy{Rules: []*ateapi.EgressRule{{Http: &ateapi.HttpRule{Hostnames: []string{"a.example.com"}}}}}
	addUnknownField(p.Rules[0])
	s, err := rulesJSON(p)
	if err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(s), &items); err != nil || len(items) != 2 || items[1]["@unknownFields"] == nil {
		t.Errorf("unknown fields are not shown: %s (%v)", s, err)
	}
	if sameRules(s, s) {
		t.Error("a policy with unknown fields equals a configuration")
	}
}
