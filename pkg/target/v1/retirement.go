package targetv1

import "context"

// Retirer is optional (CapabilityRetirement). ReviewRetirement reads the live
// owned resources associated with a saved desired state. Retire only deletes
// the exact reviewed identities at their reviewed revisions. An originally
// present object may already be absent on retry. Any replacement or changed
// object must be refused. Success confirms removal of all reviewed resources.
type Retirer interface {
	ReviewRetirement(context.Context, DesiredState) (RetirementReview, error)
	Retire(context.Context, RetirementRequest) error
}

// RetirementResource identifies a resource without exposing its contents.
type RetirementResource struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
}

// ReviewedRetirementResource pins a live identity and revision for removal.
type ReviewedRetirementResource struct {
	Object          RetirementResource `json:"object"`
	UID             string             `json:"uid"`
	ResourceVersion string             `json:"resourceVersion"`
}

// RetirementReview partitions the saved inventory by what may be removed.
type RetirementReview struct {
	Present  []ReviewedRetirementResource `json:"present"`
	Absent   []RetirementResource         `json:"absent,omitempty"`
	Retained []RetirementResource         `json:"retained,omitempty"`
}

// Validate checks the inventory shape. The driver also verifies the inventory
// against the desired state and the live target before deleting anything.
func (r RetirementReview) Validate(op string) error {
	if len(r.Present)+len(r.Absent)+len(r.Retained) == 0 {
		return Failf(KindInvalid, op, nil, "retirement inventory is required")
	}
	seen := make(map[RetirementResource]struct{})
	add := func(ref RetirementResource) error {
		if _, ok := seen[ref]; ok || ref.Kind == "" || ref.Name == "" {
			return Failf(KindInvalid, op, nil, "retirement inventory has an invalid or duplicate resource")
		}
		seen[ref] = struct{}{}
		return nil
	}
	for _, entry := range r.Present {
		if entry.UID == "" || entry.ResourceVersion == "" {
			return Failf(KindInvalid, op, nil, "retirement requires reviewed resource identities and revisions")
		}
		if err := add(entry.Object); err != nil {
			return err
		}
	}
	for _, partition := range [][]RetirementResource{r.Absent, r.Retained} {
		for _, ref := range partition {
			if err := add(ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// RetirementRequest carries the original desired state and exact approved review.
type RetirementRequest struct {
	Desired  DesiredState
	Approved RetirementReview
}

// ReviewRetirement reads the inventory through the resolved capability.
func (b *Bound) ReviewRetirement(ctx context.Context, desired DesiredState) (RetirementReview, error) {
	impl, err := capable[Retirer](b, CapabilityRetirement, "ReviewRetirement")
	if err != nil {
		return RetirementReview{}, err
	}
	if err := Abandoned(ctx, "ReviewRetirement"); err != nil {
		return RetirementReview{}, err
	}
	out, err := impl.ReviewRetirement(ctx, desired)
	if err != nil {
		return RetirementReview{}, err
	}
	return out, out.Validate("ReviewRetirement")
}

// Retire requests the removal of the approved inventory through the resolved capability.
func (b *Bound) Retire(ctx context.Context, req RetirementRequest) error {
	impl, err := capable[Retirer](b, CapabilityRetirement, "Retire")
	if err != nil {
		return err
	}
	if err := Abandoned(ctx, "Retire"); err != nil {
		return err
	}
	if err := req.Approved.Validate("Retire"); err != nil {
		return err
	}
	return impl.Retire(ctx, req)
}
