package httploader

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cshum/imagor"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSourceDiagnosticPreservesErrorsAndHidesRequestData(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		err        error
		wantCode   int
		wantKind   string
		wantStatus int
	}{
		{"upstream 502", 502, nil, 502, "http_status", 502},
		{"upstream 503", 503, nil, 503, "http_status", 503},
		{"upstream 504", 504, nil, 504, "http_status", 504},
		{"transport", 0, errors.New("secret=private-token host=192.0.2.1 /private"), 500, "transport_error", 0},
		{"timeout", 0, context.DeadlineExceeded, 408, "timeout", 0},
		{"success", 200, nil, 0, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			loader := New(WithDiagnosticLogger(zap.New(core)), WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("test"))}, nil
			})))
			req := httptest.NewRequest("GET", "http://client.example/private", nil)
			req.RemoteAddr = "192.0.2.42:1234"
			req.Header.Set("Authorization", "Bearer private-token")
			blob, err := loader.Get(req, "https://source.example/private/image.jpg?secret=private-token")
			require.NoError(t, err)
			err = blob.Err()
			if tc.wantCode == 0 {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.wantCode, imagor.WrapError(err).Code)
			}
			entries := logs.All()
			if tc.wantKind == "" {
				require.Empty(t, entries)
				return
			}
			require.Len(t, entries, 1)
			require.Equal(t, "http-loader-source", entries[0].Message)
			fields := entries[0].ContextMap()
			require.Equal(t, tc.wantKind, fields["kind"])
			require.Equal(t, "other", fields["initial_source"])
			if tc.wantStatus != 0 {
				require.EqualValues(t, tc.wantStatus, fields["status"])
			} else {
				require.NotContains(t, fields, "status")
			}
			require.NotContains(t, entries[0].Message, "private")
			require.NotContains(t, strings.ToLower(strings.Join(fieldStrings(entries[0].Context), " ")), "private")
			require.NotContains(t, strings.Join(fieldStrings(entries[0].Context), " "), "192.0.2.")
			require.Len(t, fields, 2+boolInt(tc.wantStatus != 0))
		})
	}
}

func TestSourceDiagnosticSourceClassIsAllowlisted(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://www.ixbt.com/private?token=secret", "www.ixbt.com"},
		{"https://www.ixbt.com.evil.example/private?token=secret", "other"},
	} {
		core, logs := observer.New(zapcore.WarnLevel)
		loader := New(WithDiagnosticLogger(zap.New(core)), WithTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 502, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("bad gateway"))}, nil
		})))
		blob, err := loader.Get(httptest.NewRequest("GET", "http://client.example", nil), tc.url)
		require.NoError(t, err)
		require.Equal(t, 502, imagor.WrapError(blob.Err()).Code)
		require.Len(t, logs.All(), 1)
		require.Equal(t, tc.want, logs.All()[0].ContextMap()["initial_source"])
	}
}

func TestSourceDiagnosticRealHTTPEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream failure", http.StatusBadGateway)
	}))
	defer upstream.Close()
	core, logs := observer.New(zapcore.WarnLevel)
	app := imagor.New(imagor.WithUnsafe(true), imagor.WithLoaders(New(WithDiagnosticLogger(zap.New(core)))))
	endpoint := httptest.NewServer(app)
	defer endpoint.Close()
	resp, err := endpoint.Client().Get(endpoint.URL + "/unsafe/" + upstream.URL + "/image.jpg")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Len(t, logs.All(), 1)
	require.EqualValues(t, 502, logs.All()[0].ContextMap()["status"])
}

func fieldStrings(fields []zapcore.Field) []string {
	var values []string
	for _, f := range fields {
		values = append(values, f.Key, f.String)
	}
	return values
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
