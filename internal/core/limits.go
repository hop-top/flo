package core

import (
	"errors"
	"time"

	"hop.top/flo/spec/cel"
)

// RunLimits bound what the flows of one tenant may use. A zero field sets no
// bound of its own.
type RunLimits struct {
	// Expr bounds the expressions; zero fields keep cel.DefaultLimits.
	Expr cel.Limits
	// MaxAttempts, MaxBackoff and MaxStepTimeout bound a step's retry and the
	// time of one attempt.
	MaxAttempts    int
	MaxBackoff     time.Duration
	MaxStepTimeout time.Duration
	// MaxItems is the most elements of one for_each; MaxRecords the most step
	// and element records of one run.
	MaxItems   int
	MaxRecords int
	// MaxRunBytes is the most bytes one run holds: step inputs, outputs, raw
	// responses and element items, returns, state writes and its state
	// snapshot, together.
	MaxRunBytes int
	// MaxResultBytes is the most one run returns, all returns together: it is
	// stored whole with the run.
	MaxResultBytes int
	// MaxStateKeys and MaxStateBytes bound the stored state of one flow over
	// all its runs.
	MaxStateKeys  int
	MaxStateBytes int
	// MaxParallel bounds the attempts in flight in one run.
	MaxParallel int
	// MaxPayload is the most bytes of a trigger payload, as compact JSON.
	MaxPayload int
	// PinVersion refuses a run of a version deleted since it was read.
	PinVersion bool
	// YieldRetries gives the worker back during the wait before a retry: the
	// run is queued again for that time.
	YieldRetries bool
}

// CELFailure is the failure of an expression that could not be evaluated:
// expression_limit for a passed limit, unresolved_ref for a reference with no
// value, else fallback. An *Error is returned as it is.
func CELFailure(fallback Code, err error) *Error {
	var ce *cel.Error
	if errors.As(err, &ce) {
		switch ce.Code {
		case cel.CodeLimit:
			return Wrap(CodeExpressionLimit, err)
		case cel.CodeUnresolved:
			return Wrap(CodeUnresolvedRef, err)
		}
	}
	return Wrap(fallback, err)
}
