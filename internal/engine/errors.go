package engine

import (
	"errors"
	"time"
)

type ImageNotReadyError struct {
	Image   string
	Timeout time.Duration
	Err     error
}

func (e *ImageNotReadyError) Error() string {
	return "image " + e.Image + " not ready: " + e.Err.Error()
}

func (e *ImageNotReadyError) Unwrap() []error {
	return []error{ErrImageNotReady, e.Err}
}

var (
	ErrPermanent      = errors.New("permanent deployment error")
	ErrImageNotReady  = errors.New("image not ready")
	ErrNeedsAttention = errors.New("a person must look at the pin")
	// ErrPinUnverified means that a merge of the pin was requested and that its outcome could not be read.
	ErrPinUnverified = errors.New("the outcome of the pin is not known")

	errSyncDeadline = errors.New("sync deadline reached")
	errPinDeadline  = errors.New("pin deadline reached")
)
