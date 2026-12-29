package provider

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// parseRules reads a rules_json: a list of EgressRule.
func parseRules(s string) ([]*ateapi.EgressRule, error) {
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(s), &items); err != nil {
		return nil, fmt.Errorf("not a JSON list: %w", err)
	}
	if items == nil {
		return nil, errors.New("not a JSON list: null. An empty list denies everything")
	}
	rules := make([]*ateapi.EgressRule, len(items))
	for i, item := range items {
		rules[i] = &ateapi.EgressRule{}
		if err := protojson.Unmarshal(item, rules[i]); err != nil {
			return nil, fmt.Errorf("rule %d: %w", i, err)
		}
	}
	return rules, nil
}

// canonical returns a copy of the policy without its metadata, and with
// everything that the API declares as a set in a fixed order.
func canonical(p *ateapi.EgressPolicy) *ateapi.EgressPolicy {
	p = proto.CloneOf(p)
	p.Metadata = nil
	for _, r := range p.Rules {
		slices.Sort(r.GetHttp().GetHostnames())
		slices.Sort(r.GetHttps().GetHostnames())
		slices.Sort(r.GetTlsPassthrough().GetHostnames())
		slices.Sort(r.GetHttp().GetPorts().GetNumbers())
		slices.Sort(r.GetHttps().GetPorts().GetNumbers())
		slices.Sort(r.GetTlsPassthrough().GetPorts().GetNumbers())
		for _, headers := range [][]*ateapi.CredentialHeader{
			r.GetHttp().GetEffects().GetReplaceHeaders(), r.GetHttps().GetEffects().GetReplaceHeaders(),
		} {
			slices.SortFunc(headers, func(a, b *ateapi.CredentialHeader) int {
				return cmp.Or(strings.Compare(strings.ToLower(a.GetHeader()), strings.ToLower(b.GetHeader())), bytes.Compare(encode(a), encode(b)))
			})
			for _, h := range headers {
				slices.Sort(h.GetActorJwt().GetAudiences())
				slices.Sort(h.GetTokenExchange().GetSubjectActorJwt().GetAudiences())
				slices.Sort(h.GetTokenExchange().GetResources())
				slices.Sort(h.GetTokenExchange().GetAudiences())
				slices.Sort(h.GetTokenExchange().GetScopes())
				// additional_parameters is a list, whose order counts.
			}
		}
	}
	slices.SortFunc(p.Rules, func(a, b *ateapi.EgressRule) int { return bytes.Compare(encode(a), encode(b)) })
	return p
}

// encode is the wire format, which includes fields this client does not know.
func encode(m proto.Message) []byte {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		panic(err) // only for invalid UTF-8, which neither JSON nor gRPC lets in
	}
	return b
}

func samePolicy(a, b *ateapi.EgressPolicy) bool {
	return bytes.Equal(encode(canonical(a)), encode(canonical(b)))
}

// sameRules reports whether two rules_json values mean the same policy.
func sameRules(a, b string) bool {
	x, errA := parseRules(a)
	y, errB := parseRules(b)
	if errA != nil || errB != nil {
		return false
	}
	applyRuleDefaults(x)
	applyRuleDefaults(y)
	return samePolicy(&ateapi.EgressPolicy{Rules: x}, &ateapi.EgressPolicy{Rules: y})
}

// rulesJSON is the rules_json of a policy that the server returned. Fields
// that this client does not know are shown in an extra item. It is not a valid
// rule, so such a policy never equals a configured one.
func rulesJSON(p *ateapi.EgressPolicy) (string, error) {
	p = canonical(p)
	items := []json.RawMessage{}
	for _, r := range p.GetRules() {
		s, err := compactJSON(r)
		if err != nil {
			return "", err
		}
		items = append(items, json.RawMessage(s))
	}
	if unknown := unknownFields(p.ProtoReflect()); len(unknown) > 0 {
		items = append(items, json.RawMessage(fmt.Sprintf(`{"@unknownFields":%q}`, base64.StdEncoding.EncodeToString(unknown))))
	}
	b, err := json.Marshal(items)
	return string(b), err
}

// answer is what the server returned when rules were written to it. It is kept
// in private state: as long as the server returns the same again, the policy is
// what the configuration asked for, whatever defaults the server has added.
type answer struct {
	Rules  string `json:"rules"`
	Policy []byte `json:"policy"`
}

func newAnswer(rules string, p *ateapi.EgressPolicy) ([]byte, error) {
	return json.Marshal(answer{Rules: rules, Policy: encode(canonical(p))})
}

// writtenRules returns the rules_json that stands for the live policy: the text
// that was written if the policy still is the answer to it, the text in the
// state if that means the same, and otherwise what the server has.
func writtenRules(inState string, private []byte, live *ateapi.EgressPolicy) (string, error) {
	if len(private) > 0 {
		var a answer
		// Decoded, not compared as bytes: a newer client may know more fields.
		p := &ateapi.EgressPolicy{}
		if err := json.Unmarshal(private, &a); err != nil {
			return "", fmt.Errorf("private state: %w", err)
		}
		if err := proto.Unmarshal(a.Policy, p); err != nil {
			return "", fmt.Errorf("private state: %w", err)
		}
		if samePolicy(p, live) {
			return a.Rules, nil
		}
	}
	s, err := rulesJSON(live)
	if err == nil && sameRules(s, inState) {
		return inState, nil
	}
	return s, err
}
