// Package v1 defines the contract for a single deployment verification check.
package v1

import (
	"context"
	"time"
)

// Verdict describes the evidence produced by a check.
type Verdict string

const (
	VerdictPass         Verdict = "pass"
	VerdictFail         Verdict = "fail"
	VerdictInconclusive Verdict = "inconclusive"
	VerdictError        Verdict = "error"
	VerdictCancelled    Verdict = "cancelled"
)

// Verifier observes a deployment without mutating it. A returned error means
// the check could not produce a result.
type Verifier interface {
	Metadata() VerifierMetadata
	Verify(context.Context, VerificationRequest) (VerificationResult, error)
}

// VerifierMetadata identifies the check.
type VerifierMetadata struct {
	Name string
}

// VerificationRequest identifies the deployment under observation.
type VerificationRequest struct {
	DeploymentID string
	TargetRef    string
}

// Measurement contains the numeric evidence and verdict of one sample.
type Measurement struct {
	ObservedAt time.Time
	Values     map[string]float64
	Verdict    Verdict
}

// EvidenceRef points to supporting evidence outside the verification result.
type EvidenceRef struct {
	URI string
}

// VerificationResult records the evidence and verdict of a completed check.
// Reason and evidence references must be safe to expose to operators.
type VerificationResult struct {
	Verdict      Verdict
	Measurements []Measurement
	StartedAt    time.Time
	FinishedAt   time.Time
	Reason       string
	Evidence     []EvidenceRef
}
