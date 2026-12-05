// Package catalog exposes the typed catalog and deployment services through a
// common authenticated protocol boundary.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"go.klarlabs.de/rollops/internal/api/catalog/page"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

type Repositories interface {
	catalog.Repositories
	deploy.Repositories
	Replays() port.ReplayRepository
}

// Service handles both wire transports while application services own writes.
type Service struct {
	pb.UnimplementedRollOpsServer
	repos       Repositories
	catalog     catalog.Service
	deploy      deploy.DeploymentService
	engine      *engine.Engine
	policy      *security.Policy
	lifetime    context.Context
	workerMu    sync.Mutex
	closed      bool
	workers     sync.WaitGroup
	progressing sync.Map
}

func New(lifetime context.Context, eng *engine.Engine, repos Repositories, policy *security.Policy) *Service {
	return &Service{repos: repos, catalog: catalog.New(repos), deploy: deploy.New(eng, repos),
		engine: eng, policy: policy, lifetime: lifetime}
}

// Wait waits for admitted executions after the listeners stop accepting work.
func (s *Service) Wait() {
	s.workerMu.Lock()
	s.closed = true
	s.workerMu.Unlock()
	s.workers.Wait()
}

type callerKey struct{}

// WithCaller attaches identity from the existing transport authenticator.
func WithCaller(ctx context.Context, caller rollout.Identity) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func caller(ctx context.Context) rollout.Identity {
	who, _ := ctx.Value(callerKey{}).(rollout.Identity)
	return who
}

func principal(who rollout.Identity) identity.Principal {
	kind := identity.PrincipalType(who.Kind)
	if who.Kind == "ci" {
		kind = identity.PrincipalService
	}
	return identity.Principal{ID: who.Name, Type: kind}
}

func (s *Service) permit(ctx context.Context, perm security.Permission, scope security.Scope) error {
	who := caller(ctx)
	if principal(who).Validate() != nil {
		return ErrUnauthenticated
	}
	return s.policy.Authorize(who, perm, scope)
}

func parseID[T ~string](raw string, parse func(string) (T, error)) (T, error) {
	id, err := parse(raw)
	if err != nil {
		return id, errInvalid
	}
	return id, nil
}

func listPage[T any, P any](records []T, req *pb.PageRequest, id func(T) string, view func(T) P) ([]P, string, error) {
	wanted := pageRequest(req)
	if wanted.Size < 0 {
		return nil, "", errInvalid
	}
	result, err := page.Of(records, wanted, id)
	if err != nil {
		return nil, "", errInvalid
	}
	return convert(result.Items, view), result.Next, nil
}

func pageRequest(p *pb.PageRequest) page.Request {
	return page.Request{Size: int(p.GetPageSize()), Cursor: p.GetPageToken()}
}

func convert[T, P any](records []T, view func(T) P) []P {
	out := make([]P, 0, len(records))
	for _, record := range records {
		out = append(out, view(record))
	}
	return out
}

func fingerprint(parts ...string) string {
	data, _ := json.Marshal(parts)
	return digest.Of(data).String()
}

func fingerprintKey(key string) string { return digest.Of([]byte(key)).String() }

type keyedResult[T any] struct {
	id    string
	value T
}

func replay[T any](ctx context.Context, s *Service, name, key, fingerprint string, atomic bool,
	perform func(context.Context) (keyedResult[T], error), recall func(context.Context, string) (T, error),
) (T, error) {
	var result T
	if key == "" {
		item, err := perform(ctx)
		return item.value, err
	}
	if len(key) > 256 || strings.TrimSpace(key) != key {
		return result, errInvalid
	}
	who := caller(ctx)
	rec := port.Replay{Owner: who.Kind + ":" + who.Name, Operation: name, Key: fingerprintKey(key), Fingerprint: fingerprint}
	keys := s.repos.Replays()
	run := func(ctx context.Context) error {
		existing, claimed, err := keys.Claim(ctx, rec)
		if err != nil {
			return err
		}
		if !claimed {
			if existing.Fingerprint != rec.Fingerprint || existing.Result == "" {
				return errConflict
			}
			result, err = recall(ctx, existing.Result)
			return err
		}
		item, err := perform(ctx)
		if err != nil {
			if !atomic && retryable(err) {
				return errors.Join(err, keys.Discard(context.WithoutCancel(ctx), rec))
			}
			return err
		}
		result = item.value
		// Once the effect is known, finish the durable receipt even if the
		// caller lost the connection before receiving it.
		return keys.Complete(context.WithoutCancel(ctx), rec, item.id)
	}
	var err error
	if atomic {
		err = s.repos.WithinTransaction(ctx, run)
	} else {
		err = run(ctx)
	}
	return result, err
}

func retryable(err error) bool {
	switch classify(err).Code {
	case "APPROVAL_REQUIRED", "PLAN_STALE", "FORBIDDEN", "POLICY_DENIED", "INVALID_ARGUMENT",
		"CAPABILITY_UNSUPPORTED", "NOT_FOUND", "CONFLICT", "VERIFICATION_FAILED", "TARGET_UNAVAILABLE":
		return true
	default:
		return false
	}
}
