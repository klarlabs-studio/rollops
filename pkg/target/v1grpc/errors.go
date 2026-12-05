package v1grpc

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "go.klarlabs.de/rollops/pkg/target/rollopstargetv1"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// kindToCode places a contract failure on the wire. The mapping is not
// injective in the other direction — several kinds would otherwise collapse
// onto codes.Internal — which is why the kind also travels as a status detail
// and the code is only the fallback.
var kindToCode = map[targetv1.Kind]codes.Code{
	targetv1.KindUnsupported: codes.Unimplemented,
	targetv1.KindInvalid:     codes.InvalidArgument,
	targetv1.KindNotFound:    codes.NotFound,
	targetv1.KindDenied:      codes.PermissionDenied,
	targetv1.KindConflict:    codes.Aborted,
	targetv1.KindUnavailable: codes.Unavailable,
	targetv1.KindTimeout:     codes.DeadlineExceeded,
	targetv1.KindCanceled:    codes.Canceled,
	targetv1.KindInternal:    codes.Internal,
}

// codeToKind reads a failure that carried no detail — an older plugin, or one
// written against the generated service directly. Every code the host has an
// opinion about is named; the rest are internal, which is the honest answer for
// "something went wrong and the far side did not say what".
var codeToKind = map[codes.Code]targetv1.Kind{
	codes.Unimplemented:    targetv1.KindUnsupported,
	codes.InvalidArgument:  targetv1.KindInvalid,
	codes.NotFound:         targetv1.KindNotFound,
	codes.PermissionDenied: targetv1.KindDenied,
	codes.Unauthenticated:  targetv1.KindDenied,
	codes.Aborted:          targetv1.KindConflict,
	codes.AlreadyExists:    targetv1.KindConflict,
	codes.Unavailable:      targetv1.KindUnavailable,
	codes.DeadlineExceeded: targetv1.KindTimeout,
	codes.Canceled:         targetv1.KindCanceled,
}

// toStatus turns a contract error into the error the server returns. The
// message is preserved as the status message and the structured part as a
// detail, so a host reads fields rather than prose.
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	kind := targetv1.KindOf(err)
	code, ok := kindToCode[kind]
	if !ok {
		kind, code = targetv1.KindInternal, codes.Internal
	}

	message := string(kind)
	detail := &pb.TargetError{Kind: string(kind)}
	var te *targetv1.Error
	if errors.As(err, &te) {
		if te.Message != "" {
			message = te.Message
		}
		detail.Op = te.Op
		detail.Capability = string(te.Capability)
		detail.IdempotencyKey = te.IdempotencyKey
	}

	st, attachErr := status.New(code, message).WithDetails(detail)
	if attachErr != nil {
		// The detail could not be marshalled, which leaves the code as the
		// only signal. Saying less is better than failing the call for a
		// reason the caller cannot act on.
		return status.Error(code, message)
	}
	return st.Err()
}

// fromStatus turns a wire failure back into a contract error, preferring the
// detail the far side attached and falling back to the code.
func fromStatus(op string, err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return targetv1.Failf(targetv1.KindOf(err), op, err, "%v", err)
	}

	for _, d := range st.Details() {
		te, ok := d.(*pb.TargetError)
		if !ok {
			continue
		}
		remoteOp := te.GetOp()
		if remoteOp == "" {
			remoteOp = op
		}
		at := &targetv1.Error{
			Kind:           targetv1.Kind(te.GetKind()),
			Op:             remoteOp,
			Message:        st.Message(),
			Capability:     targetv1.Capability(te.GetCapability()),
			IdempotencyKey: te.GetIdempotencyKey(),
			Err:            err,
		}
		if _, known := kindToCode[at.Kind]; !known {
			at.Kind = kindFromCode(st.Code())
		}
		return at
	}

	return &targetv1.Error{
		Kind:    kindFromCode(st.Code()),
		Op:      op,
		Message: st.Message(),
		Err:     err,
	}
}

func kindFromCode(c codes.Code) targetv1.Kind {
	if k, ok := codeToKind[c]; ok {
		return k
	}
	return targetv1.KindInternal
}
