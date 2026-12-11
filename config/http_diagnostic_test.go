package config

import (
	"flag"
	"testing"

	"github.com/cshum/imagor"
	"github.com/cshum/imagor/loader/httploader"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestHTTPLoaderDiagnosticFlag(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		app := NewImagor(fs, func() (*zap.Logger, bool) {
			args := []string{}
			if enabled {
				args = append(args, "-http-loader-diagnostic")
			}
			require.NoError(t, fs.Parse(args))
			return zap.NewNop(), false
		})
		var found *httploader.HTTPLoader
		for _, l := range app.Loaders {
			if h, ok := l.(*httploader.HTTPLoader); ok {
				found = h
			}
		}
		require.NotNil(t, found)
		if enabled {
			require.NotNil(t, found.DiagnosticLogger)
		} else {
			require.Nil(t, found.DiagnosticLogger)
		}
	}
}

func TestHTTPLoaderDiagnosticEnvironment(t *testing.T) {
	t.Setenv("HTTP_LOADER_DIAGNOSTIC", "1")
	srv := CreateServer(nil)
	app := srv.App.(*imagor.Imagor)
	loader, ok := app.Loaders[0].(*httploader.HTTPLoader)
	require.True(t, ok)
	require.NotNil(t, loader.DiagnosticLogger)
}
