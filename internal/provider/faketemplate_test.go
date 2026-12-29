package provider

import (
	"context"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// view is a template as the server returns it. Defaults are applied to stored
// objects whenever they are read, so an upgrade changes the answer.
func (f *fakeAte) viewTemplate(t *ateapi.ActorTemplate) *ateapi.ActorTemplate {
	t = clone(t)
	applySpecDefaults(t)
	if f.newDefaults {
		for _, c := range t.Containers {
			if c.Resources == nil {
				c.Resources = &ateapi.ResourceRequirements{Limits: &ateapi.Resources{MemoryBytes: 1}}
			}
		}
	}
	return t
}

func (f *fakeAte) CreateActorTemplate(_ context.Context, req *ateapi.CreateActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	t := clone(req.GetActorTemplate())
	id := key(t.GetMetadata())
	if len(t.GetContainers()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "actor_template.containers: Required value")
	}
	if f.templates[id] != nil {
		return nil, status.Errorf(codes.AlreadyExists, "ActorTemplate %s already exists", id)
	}
	if f.atespaces[t.GetMetadata().GetAtespace()] == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "atespace %s not found", t.GetMetadata().GetAtespace())
	}
	stampCreate(t.Metadata)
	t.Status = &ateapi.ActorTemplateStatus{}
	f.templates[id] = t
	return f.viewTemplate(t), nil
}

func (f *fakeAte) GetActorTemplate(_ context.Context, req *ateapi.GetActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	id := key(req.GetActorTemplate())
	t := f.templates[id]
	if t == nil {
		return nil, status.Errorf(codes.NotFound, "ActorTemplate %s not found", id)
	}
	f.advanceGolden(t)
	return f.viewTemplate(t), nil
}

// advanceGolden takes one step of the golden snapshot per read: the golden actor
// appears, then the result.
func (f *fakeAte) advanceGolden(t *ateapi.ActorTemplate) {
	view := f.viewTemplate(t)
	if view.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode() == ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED ||
		t.GetStatus().GetGoldenSnapshotStatus() != nil {
		return
	}
	ref := &ateapi.ObjectRef{Atespace: t.GetMetadata().GetAtespace(), Name: t.GetMetadata().GetUid()}
	if f.actors[key(ref)] == nil {
		m := &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name}
		stampCreate(m)
		f.actors[key(ref)] = &ateapi.Actor{
			Metadata:      m,
			ActorTemplate: &ateapi.ObjectRef{Atespace: ref.Atespace, Name: t.GetMetadata().GetName()},
			Status:        &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED},
		}
		return
	}
	golden := &ateapi.GoldenSnapshotStatus{}
	switch f.golden {
	case "stuck":
		return
	case "fail":
		golden.ErrorMessage = "GoldenActorCrashed: golden actor crashed before its snapshot was taken"
	default:
		golden.GoldenTag = ref
		delete(f.actors, key(ref))
	}
	t.Status.GoldenSnapshotStatus = golden
	stampUpdate(t.Metadata)
}

func (f *fakeAte) DeleteActorTemplate(_ context.Context, req *ateapi.DeleteActorTemplateRequest) (*ateapi.ActorTemplate, error) {
	id := key(req.GetActorTemplate())
	t := f.templates[id]
	if t == nil {
		return nil, status.Errorf(codes.NotFound, "ActorTemplate %s not found", id)
	}
	if err := checkGuards("ActorTemplate "+id, t.Metadata, req.GetOptions().GetUid(), req.GetOptions().GetVersion(), false); err != nil {
		return nil, err
	}
	// As the real one, it does not care about actors that use the template.
	delete(f.actors, t.GetMetadata().GetAtespace()+"/"+t.GetMetadata().GetUid())
	delete(f.templates, id)
	return t, nil
}
