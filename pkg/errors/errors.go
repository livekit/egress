// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package errors

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/livekit/psrpc"
	"github.com/livekit/storage"
)

func New(err string) error {
	return errors.New(err)
}

func Is(err, target error) bool {
	return errors.Is(err, target)
}

func As(err error, target any) bool {
	return errors.As(err, target)
}

var errDestinationMarker = errors.New("destination error")

type destinationError struct {
	err error
}

func (e *destinationError) Error() string {
	return e.err.Error()
}

func (e *destinationError) Unwrap() []error {
	return []error{e.err, errDestinationMarker}
}

// MarkDestinationError tags err as caused by the user-configured destination,
// preserving its message and unwrap chain.
func MarkDestinationError(err error) error {
	if err == nil {
		return nil
	}
	return &destinationError{err: err}
}

// IsDestinationError reports whether a failure was caused by the user-configured
// destination rather than by the egress service: a marked error, a 4xx or 5xx
// response from storage, or a DNS resolution failure for a user-provided host.
func IsDestinationError(err error) bool {
	if errors.Is(err, errDestinationMarker) {
		return true
	}

	var statusErr *storage.ErrorWithStatusCode
	if errors.As(err, &statusErr) && statusErr.StatusCode >= 400 && statusErr.StatusCode < 600 {
		return true
	}

	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

type reportedError struct {
	msg string
	err error
}

func (e *reportedError) Error() string {
	return e.msg
}

func (e *reportedError) Unwrap() error {
	return e.err
}

// WithReportedMessage is err with msg as its text. The original stays in the
// chain for errors.As.
func WithReportedMessage(err error, msg string) error {
	if err == nil {
		return nil
	}
	return &reportedError{msg: msg, err: err}
}

// NetworkFailure names the kind of connection failure err is, such as
// "timed out". It is empty for any other error.
func NetworkFailure(err error) string {
	var (
		dnsErr      *net.DNSError
		netErr      net.Error
		opErr       *net.OpError
		urlErr      *url.Error
		certErr     *tls.CertificateVerificationError
		recordErr   tls.RecordHeaderError
		authority   x509.UnknownAuthorityError
		hostname    x509.HostnameError
		certificate x509.CertificateInvalidError
	)
	switch {
	case errors.As(err, &dnsErr):
		if dnsErr.IsNotFound {
			return "host not found"
		}
		return "DNS lookup failed"
	case errors.As(err, &certErr), errors.As(err, &recordErr), isTLSAlert(err),
		errors.As(err, &authority), errors.As(err, &hostname), errors.As(err, &certificate):
		return "TLS handshake failed"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &opErr), errors.As(err, &urlErr), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection failed"
	}
	return ""
}

// isTLSAlert reports whether err is a TLS alert, which crypto/tls returns as
// a net.OpError named "remote error" or "local error".
func isTLSAlert(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && (opErr.Op == "remote error" || opErr.Op == "local error")
}

type ErrArray struct {
	errs []error
}

func (e *ErrArray) AppendErr(err error) {
	e.errs = append(e.errs, err)
}

func (e *ErrArray) Check(err error) {
	if err != nil {
		e.errs = append(e.errs, err)
	}
}

func (e *ErrArray) ToError() psrpc.Error {
	if len(e.errs) == 0 {
		return nil
	}

	code := psrpc.Unknown
	var errStr []string

	// Return the code for the first error of type psrpc.Error
	for _, err := range e.errs {
		var psrpcErr psrpc.Error

		if code == psrpc.Unknown && errors.As(err, &psrpcErr) {
			code = psrpcErr.Code()
		}

		errStr = append(errStr, err.Error())
	}

	return psrpc.NewErrorf(code, "%s", strings.Join(errStr, "\n"))
}

// internal errors

var (
	ErrNoConfig        = psrpc.NewErrorf(psrpc.Internal, "missing config")
	ErrGhostPadFailed  = psrpc.NewErrorf(psrpc.Internal, "failed to add ghost pad to bin")
	ErrBinAlreadyAdded = psrpc.NewErrorf(psrpc.Internal, "bin already added to pipeline")
	ErrWrongHierarchy  = psrpc.NewErrorf(psrpc.Internal, "pipeline can contain bins or elements, not both")
	ErrPipelineFrozen  = psrpc.NewErrorf(psrpc.Internal, "pipeline frozen")
	ErrSinkNotFound    = psrpc.NewErrorf(psrpc.Internal, "sink not found")
)

func ErrPadLinkFailed(src, sink, status string) error {
	return psrpc.NewErrorf(psrpc.Internal, "failed to link %s to %s: %s", src, sink, status)
}

func ErrGstPipelineError(err error) error {
	return psrpc.NewError(psrpc.Internal, err)
}

func ErrProcessFailed(process string, err error) error {
	return psrpc.NewErrorf(psrpc.Internal, "failed to launch %s: %v", process, err)
}

func ChromeError(err error) error {
	return psrpc.NewError(psrpc.Internal, err)
}

// other errors

var (
	ErrNonStreamingPipeline       = psrpc.NewErrorf(psrpc.InvalidArgument, "UpdateStream called on non-streaming egress")
	ErrNoCompatibleCodec          = psrpc.NewErrorf(psrpc.InvalidArgument, "no supported codec is compatible with all outputs")
	ErrNoCompatibleFileOutputType = psrpc.NewErrorf(psrpc.InvalidArgument, "no supported file output type is compatible with the selected codecs")
	ErrEgressNotFound             = psrpc.NewErrorf(psrpc.NotFound, "egress not found")
	ErrEgressAlreadyExists        = psrpc.NewErrorf(psrpc.AlreadyExists, "egress already exists")
	ErrSubscriptionFailed         = psrpc.NewErrorf(psrpc.Unavailable, "failed to subscribe to track")
	ErrNotEnoughCPU               = psrpc.NewErrorf(psrpc.Unavailable, "not enough CPU")
	ErrShuttingDown               = psrpc.NewErrorf(psrpc.Unavailable, "server is shutting down")
	ErrNonRetryableOutput         = psrpc.NewErrorf(psrpc.FailedPrecondition, "output configuration does not support retry")
	ErrHandlerFailedToStart       = psrpc.NewErrorf(psrpc.Internal, "handler failed to start")
	ErrHandlerExitedBeforeReady   = psrpc.NewErrorf(psrpc.FailedPrecondition, "handler exited before ready")
	ErrRoomConnectionFailed       = psrpc.NewErrorf(psrpc.Unavailable, "recording ended early: connection to room failed")
	ErrPersistentFlushing         = psrpc.NewErrorf(psrpc.Internal, "recording ended early: track stuck in persistent FlowFlushing")
)

func PageLoadError(err string) error {
	err = strings.TrimPrefix(err, "page load error ")
	return psrpc.NewErrorf(psrpc.InvalidArgument, "page load error: %s", err)
}

func TemplateError(err string) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "template error: %s", err)
}

func ErrCouldNotParseConfig(err error) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "could not parse config: %v", err)
}

func ErrNotSupported(feature string) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "%s is not yet supported", feature)
}

func ErrIncompatible(format, codec interface{}) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "format %v incompatible with codec %v", format, codec)
}

func ErrInvalidInput(field string) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "request has missing or invalid field: %s", field)
}

func ErrInvalidUrl(url string, reason string) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "invalid url %s: %s", url, reason)
}

func ErrUrlLookupUnavailable(url string, reason string) error {
	return psrpc.NewErrorf(psrpc.Unavailable, "could not resolve url %s: %s", url, reason)
}

func ErrUploadFailed(location string, err error) error {
	return psrpc.NewErrorf(psrpc.InvalidArgument, "%s upload failed: %w", location, err)
}

// ErrEncryptionFailed is for failures setting up or writing an encrypted
// recording (for example a full or unwritable temp disk). It is deliberately
// not Internal: an Internal (500) error makes the server stop accepting new
// egress requests, and this failure only affects the one recording.
func ErrEncryptionFailed(err error) error {
	return psrpc.NewErrorf(psrpc.Unavailable, "recording encryption failed: %v", err)
}

func ErrUploadQueueFull(sink string, pending int) error {
	return psrpc.NewErrorf(psrpc.Internal, "%s upload queue full (%d pending): storage cannot keep up", sink, pending)
}

func ErrParticipantNotFound(identity string) error {
	return psrpc.NewErrorf(psrpc.NotFound, "participant %s not found", identity)
}

func ErrStreamNotFound(url string) error {
	return psrpc.NewErrorf(psrpc.NotFound, "stream %s not found", url)
}

func ErrTrackNotFound(trackID string) error {
	return psrpc.NewErrorf(psrpc.NotFound, "track %s not found", trackID)
}

func ErrFeatureDisabled(feature string) error {
	return psrpc.NewErrorf(psrpc.PermissionDenied, "%s is disabled for this account", feature)
}

func ErrCPUExhausted(usage float64) error {
	return psrpc.NewErrorf(psrpc.PermissionDenied, "CPU exhausted: %.2f cores used", usage)
}

func ErrOOM(usage float64) error {
	return psrpc.NewErrorf(psrpc.PermissionDenied, "OOM: %.2f GB used", usage)
}
