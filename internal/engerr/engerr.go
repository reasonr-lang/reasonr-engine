// Package engerr holds the engine's own errors its parts share, with no
// dependency, so that the meter classifies what the kernel returns.
package engerr

import "errors"

// ErrTooHeavy: an aggregate search ran past its limit (compiler plan
// 0047): the caller narrows the report or reads it as a stream.
var ErrTooHeavy = errors.New("tooHeavy: the report runs past its limit")
