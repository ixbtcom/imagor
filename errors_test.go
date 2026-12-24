package imagor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"testing"

	"github.com/cshum/imagor/imagorpath"
	"github.com/stretchr/testify/assert"
)

func TestWrapError(t *testing.T) {
	var err error
	var e Error

	assert.Equal(t, WrapError(nil), ErrInternal)

	assert.Equal(t, ErrMethodNotAllowed, WrapError(ErrMethodNotAllowed))

	err = NewError("errorrrr", 167)
	assert.Equal(t, WrapError(errors.New(err.Error())), err)

	assert.Equal(t, ErrTimeout, WrapError(context.DeadlineExceeded))

	assert.Equal(t, true, ErrTimeout.Timeout())

	assert.Equal(t, ErrTimeout, WrapError(&url.Error{Err: context.DeadlineExceeded}))

	err = errors.New("asdfsdfsaf")
	e = WrapError(err)
	assert.Equal(t, 500, e.Code)
	assert.Contains(t, e.Error(), err.Error())

	e = NewErrorFromStatusCode(403)
	assert.Equal(t, 403, e.Code)
	assert.Contains(t, e.Error(), http.StatusText(403))

	err = &net.DNSError{IsTimeout: true}
	assert.Equal(t, ErrTimeout, WrapError(err))

	err = ErrForward{imagorpath.Params{Width: 167, Height: 169, Image: "foo"}}
	assert.Equal(t, "imagor: forward 167x169/foo", err.Error())
	assert.Equal(t, ErrUnsupportedFormat, WrapError(err))

}

func TestWrapErrorPermanentSourceFailures(t *testing.T) {
	// Origin serves a certificate that does not match the source hostname: a
	// legacy host such as mag.ixbt.com pointing to a foreign certificate.
	certErr := &url.Error{
		Op:  "Get",
		URL: "https://mag.ixbt.com/img/topIpad.png",
		Err: &tls.CertificateVerificationError{Err: x509.HostnameError{
			Certificate: &x509.Certificate{}, Host: "mag.ixbt.com",
		}},
	}
	e := WrapError(certErr)
	assert.Equal(t, http.StatusNotFound, e.Code)
	assert.Contains(t, e.Message, "certificate")

	// Source hostname does not resolve.
	e = WrapError(&url.Error{
		Op:  "Get",
		URL: "https://gone.invalid/x.png",
		Err: &net.DNSError{Err: "no such host", Name: "gone.invalid", IsNotFound: true},
	})
	assert.Equal(t, http.StatusNotFound, e.Code)

	// Unknown authority is permanent as well.
	e = WrapError(x509.UnknownAuthorityError{})
	assert.Equal(t, http.StatusNotFound, e.Code)

	// Other generic failures stay internal errors.
	assert.Equal(t, http.StatusInternalServerError, WrapError(errors.New("boom")).Code)
}

func TestWrapErrorRefusedRedirect(t *testing.T) {
	// http.Client returns the CheckRedirect error inside *url.Error.
	err := &url.Error{Op: "Get", URL: "https://example.com/a.jpg", Err: ErrSourceNotAllowed}
	assert.Equal(t, ErrSourceNotAllowed, WrapError(err))
}

// Unwrapping is the last branch of WrapError. These results predate it and must
// not depend on it, including errors that also carry an imagor Error inside.
func TestWrapErrorUnwrapKeepsOtherBranches(t *testing.T) {
	urlErr := func(err error) error { return &url.Error{Op: "Get", URL: "https://example.com/a.jpg", Err: err} }
	forward := ErrForward{imagorpath.Params{Image: "foo"}}
	hostname := x509.HostnameError{Certificate: &x509.Certificate{}, Host: "example.com"}
	tests := []struct {
		name string
		err  error
		code int
	}{
		{"nil", nil, http.StatusInternalServerError},
		{"plain imagor error", ErrTooManyRequests, http.StatusTooManyRequests},
		{"forward", forward, http.StatusNotAcceptable},
		{"wrapped forward", urlErr(forward), http.StatusInternalServerError},
		{"net timeout", urlErr(&net.DNSError{IsTimeout: true}), http.StatusRequestTimeout},
		{"wrapped imagor timeout", urlErr(ErrTimeout), http.StatusRequestTimeout},
		{"wrapped source 504 stays a timeout", urlErr(NewErrorFromStatusCode(http.StatusGatewayTimeout)), http.StatusRequestTimeout},
		{"deadline", fmt.Errorf("load: %w", context.DeadlineExceeded), http.StatusRequestTimeout},
		{"deadline joined with status", errors.Join(ErrSourceNotAllowed, context.DeadlineExceeded), http.StatusRequestTimeout},
		{"tls verification", urlErr(&tls.CertificateVerificationError{Err: hostname}), http.StatusNotFound},
		{"tls unknown authority", urlErr(x509.UnknownAuthorityError{}), http.StatusNotFound},
		{"tls joined with status", errors.Join(ErrSourceNotAllowed, hostname), http.StatusNotFound},
		{"nxdomain", urlErr(&net.DNSError{IsNotFound: true}), http.StatusNotFound},
		{"text form", errors.New(ErrMaxSizeExceeded.Error()), http.StatusBadRequest},
		{"no status inside", urlErr(errors.New("connection reset by peer")), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, WrapError(tt.err).Code)
		})
	}

	// The text branch still wins, so details appended to the message survive.
	e := WrapError(fmt.Errorf("%w: a.jpg", ErrSourceNotAllowed))
	assert.Equal(t, NewError("http source not allowed: a.jpg", http.StatusForbidden), e)
}
