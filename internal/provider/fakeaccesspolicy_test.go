package provider

import (
	"context"
	"slices"
	"strings"
	"unicode"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The fake keeps the policies and checks them as the server does. It does not
// authorize anything with them.

// viewAccessPolicy is a policy as the server returns it.
func (f *fakeAte) viewAccessPolicy(p *ateapi.AccessPolicy) *ateapi.AccessPolicy {
	p = clone(p)
	if f.newDefaults {
		for _, b := range p.Bindings {
			addUnknownBindingField(b)
		}
	}
	return p
}

func addUnknownBindingField(b *ateapi.Binding) {
	r := &ateapi.EgressRule{}
	addUnknownField(r)
	b.ProtoReflect().SetUnknown(r.ProtoReflect().GetUnknown())
}

func checkAccessPolicy(p *ateapi.AccessPolicy) error {
	invalid := func(what string) error { return status.Error(codes.InvalidArgument, "access_policy."+what) }
	if p.GetMetadata().GetName() != "default" || p.GetMetadata().GetAtespace() != "" {
		return invalid("metadata: invalid")
	}
	var roles []string
	total := 0
	for _, b := range p.GetBindings() {
		if !slices.Contains([]string{"owner", "editor", "viewer"}, b.GetRole()) || slices.Contains(roles, b.GetRole()) {
			return invalid("bindings.role: unsupported or duplicate")
		}
		roles = append(roles, b.GetRole())
		members := slices.Sorted(slices.Values(b.GetMembers()))
		if len(members) == 0 || len(slices.Compact(members)) != len(b.GetMembers()) {
			return invalid("bindings.members: required, and unique")
		}
		total += len(members)
		for _, m := range b.GetMembers() {
			id, ok := strings.CutPrefix(m, "user:")
			if !ok || strings.TrimSpace(id) == "" || id == "*" || strings.ContainsFunc(id, unicode.IsControl) {
				return invalid("bindings.members: must have non-empty \"user:<id>\" format")
			}
		}
	}
	if total > 1500 {
		return invalid("bindings: too many")
	}
	return nil
}

func (f *fakeAte) GetAtespaceAccessPolicy(_ context.Context, req *ateapi.GetAtespaceAccessPolicyRequest) (*ateapi.AccessPolicy, error) {
	name := req.GetAtespace().GetName()
	p := f.accessPolicies[name]
	if p == nil {
		return nil, status.Errorf(codes.NotFound, "AccessPolicy for atespace %s not found", name)
	}
	return f.viewAccessPolicy(p), nil
}

func (f *fakeAte) CreateAtespaceAccessPolicy(_ context.Context, req *ateapi.CreateAtespaceAccessPolicyRequest) (*ateapi.AccessPolicy, error) {
	name := req.GetAtespace().GetName()
	if err := checkAccessPolicy(req.GetAccessPolicy()); err != nil {
		return nil, err
	}
	if f.atespaces[name] == nil {
		return nil, status.Error(codes.FailedPrecondition, "parent Atespace does not exist")
	}
	if f.accessPolicies[name] != nil {
		return nil, status.Error(codes.AlreadyExists, "AccessPolicy already exists")
	}
	p := clone(req.GetAccessPolicy())
	stampCreate(p.Metadata)
	f.accessPolicies[name] = p
	return f.viewAccessPolicy(p), nil
}

func (f *fakeAte) UpdateAtespaceAccessPolicy(_ context.Context, req *ateapi.UpdateAtespaceAccessPolicyRequest) (*ateapi.AccessPolicy, error) {
	name, in := req.GetAtespace().GetName(), req.GetAccessPolicy()
	if err := checkAccessPolicy(in); err != nil {
		return nil, err
	}
	p := f.accessPolicies[name]
	if p == nil {
		return nil, status.Error(codes.NotFound, "AccessPolicy not found")
	}
	if err := checkGuards("AccessPolicy", p.Metadata, in.GetMetadata().GetUid(), in.GetMetadata().GetVersion(), true); err != nil {
		return nil, err
	}
	meta := p.Metadata
	p = clone(in)
	p.Metadata = meta
	stampUpdate(meta)
	f.accessPolicies[name] = p
	return f.viewAccessPolicy(p), nil
}

func (f *fakeAte) DeleteAtespaceAccessPolicy(_ context.Context, req *ateapi.DeleteAtespaceAccessPolicyRequest) (*ateapi.AccessPolicy, error) {
	name := req.GetAtespace().GetName()
	p := f.accessPolicies[name]
	if p == nil {
		return nil, status.Error(codes.NotFound, "AccessPolicy not found")
	}
	if err := checkGuards("AccessPolicy", p.Metadata, req.GetOptions().GetUid(), req.GetOptions().GetVersion(), false); err != nil {
		return nil, err
	}
	delete(f.accessPolicies, name)
	return p, nil
}
