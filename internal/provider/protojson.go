package provider

import (
	"encoding/json"
	"errors"
	"fmt"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// compactJSON renders m as protojson with sorted keys and no spaces, as
// jsonencode() does. protojson's own spacing is random by design.
func compactJSON(m proto.Message) (string, error) {
	b, err := protojson.Marshal(m)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	b, err = json.Marshal(v)
	return string(b), err
}

// unknownFields returns the encoded fields in m, at any depth, that this
// version of the API client has no name for. A newer server may send them, and
// protojson leaves them out without a word.
func unknownFields(m protoreflect.Message) []byte {
	out := append([]byte(nil), m.GetUnknown()...)
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap() || fd.Kind() != protoreflect.MessageKind: // no map in these messages holds a message
		case fd.IsList():
			for i := range v.List().Len() {
				out = append(out, unknownFields(v.List().Get(i).Message())...)
			}
		default:
			out = append(out, unknownFields(v.Message())...)
		}
		return true
	})
	return out
}

// parseSpec reads a spec_json: an ActorTemplate without metadata and status.
func parseSpec(s string) (*ateapi.ActorTemplate, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &top); err != nil {
		return nil, fmt.Errorf("not a JSON object: %w", err)
	}
	if top == nil {
		return nil, errors.New("not a JSON object: null")
	}
	for _, k := range []string{"metadata", "status"} {
		if _, ok := top[k]; ok {
			return nil, fmt.Errorf("%q does not belong here: the resource sets the metadata, and the server the status", k)
		}
	}
	t := &ateapi.ActorTemplate{}
	if err := protojson.Unmarshal([]byte(s), t); err != nil {
		return nil, err
	}
	return t, nil
}

// specJSON is the spec_json of a template that the server returned.
func specJSON(t *ateapi.ActorTemplate) (string, error) {
	t = proto.CloneOf(t)
	t.Metadata, t.Status = nil, nil
	if len(unknownFields(t.ProtoReflect())) > 0 {
		return "", errors.New("the template has fields that this version of the provider does not know; a newer one is needed")
	}
	return compactJSON(t)
}

// sameSpec reports whether two spec_json values mean the same template.
func sameSpec(a, b string) bool {
	x, errA := parseSpec(a)
	y, errB := parseSpec(b)
	if errA != nil || errB != nil {
		return false
	}
	applySpecDefaults(x)
	applySpecDefaults(y)
	return proto.Equal(x, y)
}

// applySpecDefaults fills in what the server does at v1.1.0
// (cmd/ateapi/internal/defaults). It is only used to compare, for example an
// imported template with its configuration.
func applySpecDefaults(t *ateapi.ActorTemplate) {
	if t.SnapshotConfig == nil {
		t.SnapshotConfig = &ateapi.SnapshotConfig{}
	}
	sc := t.SnapshotConfig
	if sc.PreferredFidelity == ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_UNSPECIFIED {
		sc.PreferredFidelity = ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
	}
	if sc.GoldenSnapshotConfig == nil {
		sc.GoldenSnapshotConfig = &ateapi.GoldenSnapshotConfig{}
	}
	if sc.GoldenSnapshotConfig.Mode == ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_UNSPECIFIED {
		sc.GoldenSnapshotConfig.Mode = ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED
	}
	for _, c := range t.GetContainers() {
		if p := c.GetWakeupProbe(); p != nil {
			if p.TimeoutSeconds == 0 {
				p.TimeoutSeconds = 30
			}
			if p.HttpGet != nil && p.HttpGet.Path == "" {
				p.HttpGet.Path = "/"
			}
		}
	}
	applyRuleDefaults(t.GetGoldenEgressPolicy().GetRules())
}

// applyRuleDefaults is applySpecDefaults for egress rules.
func applyRuleDefaults(rules []*ateapi.EgressRule) {
	for _, r := range rules {
		if h := r.GetHttp(); h != nil && h.Ports == nil {
			h.Ports = &ateapi.Ports{Numbers: []int32{80}}
		}
		if h := r.GetHttps(); h != nil && h.Ports == nil {
			h.Ports = &ateapi.Ports{Numbers: []int32{443}}
		}
	}
}
