// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package resolvers shares HTTP failure handling across acquisition adapters.
package resolvers

import (
	"errors"

	"papio/internal/budget"
	"papio/internal/resolver"
)

// RequestFailure preserves the scheduler's local admission verdict, not the
// enclosing transport error: even a url.Error can name a private request URL.
func RequestFailure(source string, err error) error {
	var deferred *budget.ErrDeferred
	if errors.As(err, &deferred) {
		return &resolver.TemporaryError{Err: deferred}
	}
	var exceeded *budget.ErrExceeded
	if errors.As(err, &exceeded) {
		return &resolver.TemporaryError{Err: exceeded}
	}
	return &resolver.TemporaryError{Err: clientFailure{source, err}}
}

// Keep errors.Is compatibility without printing or unwrapping a transport's
// URL, headers or other private details.
type clientFailure struct {
	source string
	cause  error
}

func (e clientFailure) Error() string        { return e.source + ": request failed" }
func (e clientFailure) Is(target error) bool { return errors.Is(e.cause, target) }
