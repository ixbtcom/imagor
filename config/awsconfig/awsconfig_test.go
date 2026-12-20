package awsconfig

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cshum/imagor"
	"github.com/cshum/imagor/config"
	"github.com/cshum/imagor/storage/s3storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestS3Empty(t *testing.T) {
	srv := config.CreateServer([]string{}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	assert.Equal(t, 1, len(app.Loaders))
	assert.Empty(t, app.Storages)
	assert.Empty(t, app.ResultStorages)
}

func TestS3Loader(t *testing.T) {
	srv := config.CreateServer([]string{
		"-aws-region", "asdf",
		"-aws-access-key-id", "asdf",
		"-aws-secret-access-key", "asdf",
		"-s3-endpoint", "asdfasdf",
		"-s3-force-path-style",
		"-s3-safe-chars", "!",

		"-s3-loader-bucket", "a",
		"-s3-loader-base-dir", "foo",
		"-s3-loader-path-prefix", "abcd",
	}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	loader := app.Loaders[0].(*s3storage.S3Storage)
	assert.Equal(t, "a", loader.Bucket)
	assert.Equal(t, "/foo/", loader.BaseDir)
	assert.Equal(t, "/abcd/", loader.PathPrefix)
	assert.Equal(t, "!", loader.SafeChars)
}

func TestS3Storage(t *testing.T) {
	srv := config.CreateServer([]string{
		"-aws-region", "asdf",
		"-aws-access-key-id", "asdf",
		"-aws-secret-access-key", "asdf",
		"-s3-endpoint", "asdfasdf",
		"-s3-force-path-style",
		"-s3-safe-chars", "!",

		"-s3-storage-bucket", "a",
		"-s3-storage-base-dir", "foo",
		"-s3-storage-path-prefix", "abcd",

		"-s3-result-storage-bucket", "b",
		"-s3-result-storage-base-dir", "bar",
		"-s3-result-storage-path-prefix", "bcda",
	}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	assert.Equal(t, 1, len(app.Loaders))
	storage := app.Storages[0].(*s3storage.S3Storage)
	assert.Equal(t, "a", storage.Bucket)
	assert.Equal(t, "/foo/", storage.BaseDir)
	assert.Equal(t, "/abcd/", storage.PathPrefix)
	assert.Equal(t, "!", storage.SafeChars)

	resultStorage := app.ResultStorages[0].(*s3storage.S3Storage)
	assert.Equal(t, "b", resultStorage.Bucket)
	assert.Equal(t, "/bar/", resultStorage.BaseDir)
	assert.Equal(t, "/bcda/", resultStorage.PathPrefix)
	assert.Equal(t, "!", resultStorage.SafeChars)
}

func TestS3SessionOverride(t *testing.T) {
	srv := config.CreateServer([]string{
		"-aws-loader-region", "asdf",
		"-aws-loader-access-key-id", "asdf",
		"-aws-loader-secret-access-key", "asdf",
		"-s3-loader-endpoint", "asdfasdf",

		"-aws-storage-region", "ghkj",
		"-aws-storage-access-key-id", "ghkj",
		"-aws-storage-secret-access-key", "ghkj",
		"-s3-storage-endpoint", "asdfasdf",

		"-aws-result-storage-region", "qwer",
		"-aws-result-storage-access-key-id", "qwer",
		"-aws-result-storage-secret-access-key", "qwer",
		"-s3-result-storage-endpoint", "asdfasdf",

		"-s3-force-path-style",
		"-s3-safe-chars", "!",

		"-s3-loader-bucket", "a",
		"-s3-loader-base-dir", "foo",
		"-s3-loader-path-prefix", "abcd",

		"-s3-storage-bucket", "a",
		"-s3-storage-base-dir", "foo",
		"-s3-storage-path-prefix", "abcd",

		"-s3-result-storage-bucket", "b",
		"-s3-result-storage-base-dir", "bar",
		"-s3-result-storage-path-prefix", "bcda",
	}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	loader := app.Loaders[0].(*s3storage.S3Storage)
	assert.Equal(t, "a", loader.Bucket)
	assert.Equal(t, "/foo/", loader.BaseDir)
	assert.Equal(t, "/abcd/", loader.PathPrefix)
	assert.Equal(t, "!", loader.SafeChars)

	storage := app.Storages[0].(*s3storage.S3Storage)
	assert.Equal(t, "a", storage.Bucket)
	assert.Equal(t, "/foo/", storage.BaseDir)
	assert.Equal(t, "/abcd/", storage.PathPrefix)
	assert.Equal(t, "!", storage.SafeChars)

	resultStorage := app.ResultStorages[0].(*s3storage.S3Storage)
	assert.Equal(t, "b", resultStorage.Bucket)
	assert.Equal(t, "/bar/", resultStorage.BaseDir)
	assert.Equal(t, "/bcda/", resultStorage.PathPrefix)
	assert.Equal(t, "!", resultStorage.SafeChars)
}

func TestS3StorageClassWithResultStorageBucket(t *testing.T) {
	srv := config.CreateServer([]string{
		"-s3-storage-class", "asdf",
		"-s3-storage-bucket", "a",
		"-s3-result-storage-bucket", "b",
	}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	storage := app.Storages[0].(*s3storage.S3Storage)
	assert.Equal(t, "STANDARD", storage.StorageClass)

}

func TestS3StorageClassWithoutResultStorageBucket(t *testing.T) {
	srv := config.CreateServer([]string{
		"-s3-storage-class", "asdf",
		"-s3-storage-bucket", "a",
	}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	storage := app.Storages[0].(*s3storage.S3Storage)
	assert.Equal(t, "STANDARD", storage.StorageClass)

}

func TestS3StorageClass(t *testing.T) {
	srv := config.CreateServer([]string{
		"-s3-storage-class", "asdf",
		"-s3-storage-bucket", "a",
	}, WithAWS)
	app := srv.App.(*imagor.Imagor)
	storage := app.Storages[0].(*s3storage.S3Storage)
	assert.Equal(t, "STANDARD", storage.StorageClass)

	srv = config.CreateServer([]string{
		"-s3-storage-class", "REDUCED_REDUNDANCY",
		"-s3-storage-bucket", "a",
	}, WithAWS)
	app = srv.App.(*imagor.Imagor)
	storage = app.Storages[0].(*s3storage.S3Storage)
	assert.Equal(t, "REDUCED_REDUNDANCY", storage.StorageClass)
}

func TestS3PerComponentSafeChars(t *testing.T) {
	t.Run("unset component flags inherit global S3_SAFE_CHARS", func(t *testing.T) {
		t.Setenv("S3_SAFE_CHARS", "--")
		srv := config.CreateServer([]string{
			"-aws-region", "us-east-1",
			"-s3-loader-bucket", "loader-b",
			"-s3-storage-bucket", "storage-b",
			"-s3-result-storage-bucket", "result-b",
		}, WithAWS)
		app := srv.App.(*imagor.Imagor)
		assert.Equal(t, "--", app.Loaders[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "--", app.Storages[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "--", app.ResultStorages[0].(*s3storage.S3Storage).SafeChars)
	})

	t.Run("explicit empty env var resets global -- inheritance", func(t *testing.T) {
		t.Setenv("S3_SAFE_CHARS", "--")
		t.Setenv("S3_RESULT_STORAGE_SAFE_CHARS", "")
		t.Setenv("S3_STORAGE_SAFE_CHARS", "[]")
		srv := config.CreateServer([]string{
			"-aws-region", "us-east-1",
			"-s3-loader-bucket", "loader-b",
			"-s3-storage-bucket", "storage-b",
			"-s3-result-storage-bucket", "result-b",
		}, WithAWS)
		app := srv.App.(*imagor.Imagor)
		assert.Equal(t, "--", app.Loaders[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "[]", app.Storages[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "", app.ResultStorages[0].(*s3storage.S3Storage).SafeChars)
	})

	t.Run("explicit empty CLI flag resets global -- inheritance", func(t *testing.T) {
		t.Setenv("S3_SAFE_CHARS", "--")
		srv := config.CreateServer([]string{
			"-aws-region", "us-east-1",
			"-s3-loader-bucket", "loader-b",
			"-s3-storage-bucket", "storage-b",
			"-s3-result-storage-bucket", "result-b",
			"-s3-result-storage-safe-chars=",
		}, WithAWS)
		app := srv.App.(*imagor.Imagor)
		assert.Equal(t, "--", app.Loaders[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "--", app.Storages[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "", app.ResultStorages[0].(*s3storage.S3Storage).SafeChars)
	})

	t.Run("default sentinel resets global -- inheritance via env and CLI", func(t *testing.T) {
		t.Setenv("S3_SAFE_CHARS", "--")
		t.Setenv("S3_RESULT_STORAGE_SAFE_CHARS", "default")
		srv := config.CreateServer([]string{
			"-aws-region", "us-east-1",
			"-s3-loader-bucket", "loader-b",
			"-s3-storage-bucket", "storage-b",
			"-s3-result-storage-bucket", "result-b",
			"-s3-storage-safe-chars", "DEFAULT",
		}, WithAWS)
		app := srv.App.(*imagor.Imagor)
		assert.Equal(t, "--", app.Loaders[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "", app.Storages[0].(*s3storage.S3Storage).SafeChars)
		assert.Equal(t, "", app.ResultStorages[0].(*s3storage.S3Storage).SafeChars)
	})

	t.Run("CLI flag overrides empty env var", func(t *testing.T) {
		t.Setenv("S3_SAFE_CHARS", "--")
		t.Setenv("S3_RESULT_STORAGE_SAFE_CHARS", "")
		srv := config.CreateServer([]string{
			"-aws-region", "us-east-1",
			"-s3-result-storage-bucket", "result-b",
			"-s3-result-storage-safe-chars", "{}",
		}, WithAWS)
		app := srv.App.(*imagor.Imagor)
		assert.Equal(t, "{}", app.ResultStorages[0].(*s3storage.S3Storage).SafeChars)
	})

	t.Run("s3 router loader respects S3_LOADER_SAFE_CHARS", func(t *testing.T) {
		t.Setenv("S3_SAFE_CHARS", "")
		t.Setenv("S3_LOADER_SAFE_CHARS", "--")
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "router.yaml")
		err := os.WriteFile(cfgPath, []byte("routing_pattern: '^(?P<bucket>[^/]+)/(?P<path>.+)$'\n"), 0o600)
		require.NoError(t, err)

		var gotRawPath string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRawPath = r.URL.Path
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer ts.Close()

		srv := config.CreateServer([]string{
			"-aws-region", "us-east-1",
			"-aws-access-key-id", "k",
			"-aws-secret-access-key", "s",
			"-s3-endpoint", ts.URL,
			"-s3-force-path-style",
			"-s3-loader-bucket-router-config", cfgPath,
		}, WithAWS)
		app := srv.App.(*imagor.Imagor)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		blob, err := app.Loaders[0].Get(req, "bkt/dir/фото [1].jpg")
		require.NoError(t, err)
		data, err := blob.ReadAll()
		require.NoError(t, err)
		assert.Equal(t, "ok", string(data))
		assert.Equal(t, "/bkt/dir/фото [1].jpg", gotRawPath)
	})

	for _, resultVal := range []string{"", "default"} {
		name := "loader=-- and result=" + resultVal
		t.Run(name, func(t *testing.T) {
			t.Setenv("S3_SAFE_CHARS", "--")
			t.Setenv("S3_LOADER_SAFE_CHARS", "--")
			t.Setenv("S3_RESULT_STORAGE_SAFE_CHARS", resultVal)

			var gotLoaderKey, gotResultKey string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Record the S3 object key as decoded by net/http (one URL layer,
				// matching what an S3 server receives as the object key).
				p := strings.TrimPrefix(r.URL.Path, "/")
				_, key, _ := strings.Cut(p, "/")
				switch r.Method {
				case http.MethodGet:
					gotLoaderKey = key
					w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("img"))
				case http.MethodPut:
					gotResultKey = key
					w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer ts.Close()

			srv := config.CreateServer([]string{
				"-aws-region", "us-east-1",
				"-aws-access-key-id", "k",
				"-aws-secret-access-key", "s",
				"-s3-endpoint", ts.URL,
				"-s3-force-path-style",
				"-s3-loader-bucket", "src-bkt",
				"-s3-result-storage-bucket", "res-bkt",
			}, WithAWS)
			app := srv.App.(*imagor.Imagor)
			loader := app.Loaders[0].(*s3storage.S3Storage)
			resultStorage := app.ResultStorages[0].(*s3storage.S3Storage)

			// Key with S3 safe chars (!"()*), special chars ([:]#%), space, Cyrillic, and non-printable bytes.
			rawKey := "dir/фото [1]:!(test)*\"#\x01\x1f\x7f.jpg"

			loaderKey, ok := loader.Path(rawKey)
			require.True(t, ok)
			assert.Equal(t, rawKey, loaderKey)

			resKey, ok := resultStorage.Path(rawKey)
			require.True(t, ok)
			expectedEscaped := "dir/%D1%84%D0%BE%D1%82%D0%BE+%5B1%5D%3A!(test)*\"%23%01%1F%7F.jpg"
			assert.Equal(t, expectedEscaped, resKey)

			// Verify live HTTP requests preserve unescaped loader key and percent-escaped result key.
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			blob, err := loader.Get(req, rawKey)
			require.NoError(t, err)
			_, err = blob.ReadAll()
			require.NoError(t, err)
			assert.Equal(t, rawKey, gotLoaderKey)

			err = resultStorage.Put(context.Background(), rawKey, imagor.NewBlobFromBytes([]byte("res")))
			require.NoError(t, err)
			assert.Equal(t, expectedEscaped, gotResultKey)
			// Ensure no raw control bytes or unescaped brackets/Cyrillic leaked into result key.
			_, unescErr := url.PathUnescape(gotResultKey)
			assert.NoError(t, unescErr)
		})
	}
}
