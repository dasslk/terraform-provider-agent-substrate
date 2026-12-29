package provider

import (
	"context"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

// viewPolicy is a policy as the server returns it, with the defaults of today.
func (f *fakeAte) viewPolicy(p *ateapi.EgressPolicy) *ateapi.EgressPolicy {
	p = clone(p)
	applyRuleDefaults(p.Rules)
	if f.newDefaults {
		for _, r := range p.Rules {
			if t := r.GetTlsPassthrough(); t != nil && t.Ports == nil {
				t.Ports = &ateapi.Ports{All: &ateapi.AllPorts{}}
			}
			addUnknownField(r) // a default this client has no name for
		}
	}
	return p
}

func addUnknownField(r *ateapi.EgressRule) {
	r.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 1000, protowire.VarintType), 1))
}

func checkPolicy(actor *ateapi.ObjectRef, p *ateapi.EgressPolicy) error {
	if p.GetMetadata().GetName() != "default" || p.GetMetadata().GetAtespace() != actor.GetAtespace() {
		return status.Error(codes.InvalidArgument, "egress_policy.metadata: does not match")
	}
	for _, r := range p.GetRules() {
		if r.GetHttp() == nil && r.GetHttps() == nil && r.GetTlsPassthrough() == nil {
			return status.Error(codes.InvalidArgument, "egress_policy.rules: must specify one of http, https, tls_passthrough")
		}
	}
	return nil
}

func (f *fakeAte) GetActorEgressPolicy(_ context.Context, req *ateapi.GetActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	p := f.policies[key(req.GetActor())]
	if p == nil {
		return nil, status.Errorf(codes.NotFound, "EgressPolicy for actor %s not found", key(req.GetActor()))
	}
	return f.viewPolicy(p), nil
}

func (f *fakeAte) CreateActorEgressPolicy(_ context.Context, req *ateapi.CreateActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	id := key(req.GetActor())
	if err := checkPolicy(req.GetActor(), req.GetEgressPolicy()); err != nil {
		return nil, err
	}
	if f.actors[id] == nil {
		return nil, status.Error(codes.FailedPrecondition, "parent Actor does not exist")
	}
	if f.policies[id] != nil {
		return nil, status.Error(codes.AlreadyExists, "EgressPolicy already exists")
	}
	p := clone(req.GetEgressPolicy())
	stampCreate(p.Metadata)
	f.policies[id] = p
	return f.viewPolicy(p), nil
}

func (f *fakeAte) UpdateActorEgressPolicy(_ context.Context, req *ateapi.UpdateActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	in := req.GetEgressPolicy()
	if err := checkPolicy(req.GetActor(), in); err != nil {
		return nil, err
	}
	id := key(req.GetActor())
	p := f.policies[id]
	if p == nil {
		return nil, status.Error(codes.NotFound, "EgressPolicy not found")
	}
	if err := checkGuards("EgressPolicy", p.Metadata, in.GetMetadata().GetUid(), in.GetMetadata().GetVersion(), true); err != nil {
		return nil, err
	}
	meta := p.Metadata
	p = clone(in)
	p.Metadata = meta
	stampUpdate(meta)
	f.policies[id] = p
	return f.viewPolicy(p), nil
}

func (f *fakeAte) DeleteActorEgressPolicy(_ context.Context, req *ateapi.DeleteActorEgressPolicyRequest) (*ateapi.EgressPolicy, error) {
	id := key(req.GetActor())
	p := f.policies[id]
	if p == nil {
		return nil, status.Error(codes.NotFound, "EgressPolicy not found")
	}
	if err := checkGuards("EgressPolicy", p.Metadata, req.GetOptions().GetUid(), req.GetOptions().GetVersion(), false); err != nil {
		return nil, err
	}
	delete(f.policies, id)
	return p, nil
}
