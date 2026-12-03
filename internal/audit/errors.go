package audit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
)

// Error classes reported in delivery status. They describe what failed
// without the receiver's message, which can echo request content.
const (
	ClassConfig         = "config"
	ClassAuth           = "auth"
	ClassTLS            = "tls"
	ClassNetwork        = "network"
	ClassTimeout        = "timeout"
	ClassThrottled      = "throttled"
	ClassRejected       = "rejected"
	ClassServer         = "server"
	ClassUnacknowledged = "unacknowledged"
	ClassUnknown        = "unknown"
)

// DeliveryError is a classified delivery failure.
type DeliveryError struct {
	Class  string
	Status int
	Err    error
}

func (e *DeliveryError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s (HTTP %d): %v", e.Class, e.Status, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.Class, e.Err)
}
func (e *DeliveryError) Unwrap() error { return e.Err }

// httpError classifies a non-success HTTP status.
func httpError(system string, status int) error {
	class := ClassServer
	switch {
	case status == 401 || status == 403:
		class = ClassAuth
	case status == 429 || status == 503:
		class = ClassThrottled
	case status == 408:
		class = ClassTimeout
	case status >= 400 && status < 500:
		class = ClassRejected
	}
	return &DeliveryError{Class: class, Status: status, Err: fmt.Errorf("%s HTTP %d", system, status)}
}

// Classify returns the class and HTTP status of a delivery failure.
func Classify(err error) (string, int) {
	if err == nil {
		return "", 0
	}
	var d *DeliveryError
	if errors.As(err, &d) {
		return d.Class, d.Status
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ClassTimeout, 0
	}
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	var verification *tls.CertificateVerificationError
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &record) || errors.As(err, &verification) {
		return ClassTLS, 0
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ClassTimeout, 0
	}
	var op *net.OpError
	var dns *net.DNSError
	if errors.As(err, &op) || errors.As(err, &dns) {
		return ClassNetwork, 0
	}
	return ClassUnknown, 0
}
