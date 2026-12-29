package provider

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (f *fakeAte) CreateActor(_ context.Context, req *ateapi.CreateActorRequest) (*ateapi.Actor, error) {
	a := clone(req.GetActor())
	id := key(a.GetMetadata())
	if f.actors[id] != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Actor %s already exists", id)
	}
	if f.atespaces[a.GetMetadata().GetAtespace()] == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Atespace %s not found", a.GetMetadata().GetAtespace())
	}
	t := f.templates[key(a.GetActorTemplate())]
	if t == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "ActorTemplate %s not found", key(a.GetActorTemplate()))
	}
	stampCreate(a.Metadata)
	a.Status = &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
	if t.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag() != nil {
		a.Status.Snapshots = []*ateapi.Snapshot{{
			Uuid: uuid.NewString(), Generation: 1, Owner: ateapi.SnapshotOwner_SNAPSHOT_OWNER_TAG,
			ActorTemplateUid: t.GetMetadata().GetUid(),
		}}
	}
	f.actors[id] = a
	return clone(a), nil
}

func (f *fakeAte) UpdateActor(_ context.Context, req *ateapi.UpdateActorRequest) (*ateapi.Actor, error) {
	in := req.GetActor()
	id := key(in.GetMetadata())
	a := f.actors[id]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "actor %s not found", id)
	}
	if err := checkGuards("Actor "+id, a.Metadata, in.GetMetadata().GetUid(), in.GetMetadata().GetVersion(), true); err != nil {
		return nil, err
	}
	if s := in.GetWorkerSelector(); s != nil && len(s.MatchLabels) == 0 {
		return nil, status.Error(codes.InvalidArgument, "actor.worker_selector.match_labels: must have at least 1 property")
	}
	if !proto.Equal(a.GetSourceTag(), in.GetSourceTag()) {
		return nil, status.Error(codes.InvalidArgument, "actor.source_tag: field is immutable")
	}
	if !proto.Equal(a.GetActorTemplate(), in.GetActorTemplate()) {
		if s := a.GetStatus().GetState(); s != ateapi.ActorState_ACTOR_STATE_SUSPENDED {
			return nil, status.Errorf(codes.FailedPrecondition, "actor must be ACTOR_STATE_SUSPENDED to change its actor template (got: %s)", s)
		}
		next, old := f.templates[key(in.GetActorTemplate())], f.templates[key(a.GetActorTemplate())]
		if next == nil {
			return nil, status.Errorf(codes.FailedPrecondition, "ActorTemplate %s not found", key(in.GetActorTemplate()))
		}
		if old != nil && !slices.EqualFunc(old.GetVolumes(), next.GetVolumes(), equalProto) {
			return nil, status.Error(codes.FailedPrecondition, "volumes differ between the current and the new actor template")
		}
	}
	a.ActorTemplate, a.WorkerSelector = clone(in.GetActorTemplate()), clone(in.GetWorkerSelector())
	stampUpdate(a.Metadata)
	return clone(a), nil
}

func (f *fakeAte) SuspendActor(_ context.Context, req *ateapi.SuspendActorRequest) (*ateapi.SuspendActorResponse, error) {
	id := key(req.GetActor())
	a := f.actors[id]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", id)
	}
	if err := checkGuards("Actor "+id, a.Metadata, req.GetOptions().GetUid(), req.GetOptions().GetVersion(), false); err != nil {
		return nil, err
	}
	f.suspendMode = req.GetOptions().GetMode()
	t := f.templates[key(a.GetActorTemplate())]
	if t == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "ActorTemplate %s not found", key(a.GetActorTemplate()))
	}
	switch s := a.GetStatus().GetState(); s {
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
	case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
		a.Status.State = ateapi.ActorState_ACTOR_STATE_SUSPENDED
		a.Status.Snapshots = []*ateapi.Snapshot{{
			Uuid: uuid.NewString(), Generation: 2, Owner: ateapi.SnapshotOwner_SNAPSHOT_OWNER_ACTOR,
			ActorTemplateUid: t.GetMetadata().GetUid(),
		}}
		stampUpdate(a.Metadata)
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "MarkSuspending prerequisite not met for Actor: %s (got: %v)", id, s)
	}
	return &ateapi.SuspendActorResponse{Actor: clone(a)}, nil
}

func (f *fakeAte) DeleteActor(_ context.Context, req *ateapi.DeleteActorRequest) (*ateapi.Actor, error) {
	id := key(req.GetActor())
	a := f.actors[id]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", id)
	}
	if err := checkGuards("Actor "+id, a.Metadata, req.GetOptions().GetUid(), req.GetOptions().GetVersion(), false); err != nil {
		return nil, err
	}
	delete(f.actors, id)
	delete(f.policies, id) // the policy goes with its actor
	return a, nil
}

func (f *fakeAte) GetActor(_ context.Context, req *ateapi.GetActorRequest) (*ateapi.Actor, error) {
	a := f.actors[key(req.GetActor())]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", key(req.GetActor()))
	}
	return clone(a), nil
}

// ListActors returns one actor per page.
func (f *fakeAte) ListActors(_ context.Context, req *ateapi.ListActorsRequest) (*ateapi.ListActorsResponse, error) {
	resp := &ateapi.ListActorsResponse{}
	for _, id := range slices.Sorted(maps.Keys(f.actors)) {
		if id <= req.GetOptions().GetPageToken() {
			continue
		}
		if len(resp.Actors) == 1 {
			resp.NextPageToken = key(resp.Actors[0].GetMetadata())
			break
		}
		resp.Actors = append(resp.Actors, clone(f.actors[id]))
	}
	return resp, nil
}

// addActor creates an actor behind the provider's back.
func (f *fakeAte) addActor(atespace, name, template string) *ateapi.Actor {
	m := &ateapi.ResourceMetadata{Atespace: atespace, Name: name}
	stampCreate(m)
	a := &ateapi.Actor{
		Metadata:      m,
		ActorTemplate: &ateapi.ObjectRef{Atespace: "team-a", Name: template},
		Status:        &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_RUNNING},
	}
	f.edit(func() { f.actors[key(m)] = a })
	return a
}

// addTemplate creates a template with the given volumes, whose golden snapshot
// is ready, behind the provider's back.
func (f *fakeAte) addTemplate(atespace, name string, volumes ...string) {
	m := &ateapi.ResourceMetadata{Atespace: atespace, Name: name}
	stampCreate(m)
	t := &ateapi.ActorTemplate{
		Metadata:   m,
		Containers: []*ateapi.Container{{Name: "main", Image: "example.com/" + name + "@sha256:0"}},
		Status: &ateapi.ActorTemplateStatus{GoldenSnapshotStatus: &ateapi.GoldenSnapshotStatus{
			GoldenTag: &ateapi.ObjectRef{Atespace: atespace, Name: m.Uid},
		}},
	}
	for _, v := range volumes {
		t.Volumes = append(t.Volumes, &ateapi.Volume{Name: v, DurableDir: &ateapi.DurableDirVolumeSource{}})
		t.Containers[0].VolumeMounts = append(t.Containers[0].VolumeMounts, &ateapi.VolumeMount{Name: v, MountPath: "/" + v})
	}
	f.edit(func() { f.templates[key(m)] = t })
}

// setState moves an actor to a state, as a resume or a crash does.
func (f *fakeAte) setState(id string, s ateapi.ActorState) {
	f.edit(func() {
		f.actors[id].Status.State = s
		stampUpdate(f.actors[id].Metadata)
	})
}
