package s3storage

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cshum/imagor"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestS3Store_Path(t *testing.T) {
	tests := []struct {
		name           string
		bucket         string
		baseDir        string
		baseURI        string
		image          string
		safeChars      string
		expectedPath   string
		expectedBucket string
		expectedOk     bool
	}{
		{
			name:           "defaults ok",
			bucket:         "mybucket",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "foo/bar",
			expectedOk:     true,
		},
		{
			name:           "escape unsafe chars",
			bucket:         "mybucket",
			image:          "/foo/b{:}ar",
			expectedBucket: "mybucket",
			expectedPath:   "foo/b%7B%3A%7Dar",
			expectedOk:     true,
		},
		{
			name:           "escape safe chars",
			bucket:         "mybucket",
			image:          "/foo/b{:}\"ar",
			expectedBucket: "mybucket",
			expectedPath:   "foo/b{%3A}\"ar",
			safeChars:      "{}",
			expectedOk:     true,
		},
		{
			name:           "no-op safe chars",
			bucket:         "mybucket",
			image:          "/foo/b{:}\"ar",
			expectedBucket: "mybucket",
			expectedPath:   "foo/b{:}\"ar",
			safeChars:      "--",
			expectedOk:     true,
		},
		{
			name:           "path under with base uri",
			bucket:         "mybucket",
			baseDir:        "/home/imagor",
			baseURI:        "/foo",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "home/imagor/bar",
			expectedOk:     true,
		},
		{
			name:           "path under no base uri",
			bucket:         "mybucket",
			baseDir:        "/home/imagor",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "home/imagor/foo/bar",
			expectedOk:     true,
		},
		{
			name:           "path not under",
			bucket:         "mybucket",
			baseDir:        "/home/imagor",
			baseURI:        "/foo",
			image:          "/fooo/bar",
			expectedBucket: "mybucket",
			expectedOk:     false,
		},
		{
			name:           "extract bucket path under",
			bucket:         "mybucket/home/imagor",
			baseURI:        "/foo",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "home/imagor/bar",
			expectedOk:     true,
		},
		{
			name:           "leading slash stripped with root base dir",
			bucket:         "mybucket",
			baseDir:        "/",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "foo/bar",
			expectedOk:     true,
		},
		{
			name:           "leading slash stripped with nested base dir",
			bucket:         "mybucket",
			baseDir:        "/images",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "images/foo/bar",
			expectedOk:     true,
		},
		{
			name:           "leading slash stripped with base uri and root base dir",
			bucket:         "mybucket",
			baseDir:        "/",
			baseURI:        "/api",
			image:          "/api/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "foo/bar",
			expectedOk:     true,
		},
		{
			name:           "no leading slash when base dir doesn't start with slash",
			bucket:         "mybucket",
			baseDir:        "images",
			image:          "/foo/bar",
			expectedBucket: "mybucket",
			expectedPath:   "images/foo/bar",
			expectedOk:     true,
		},
		{
			name:           "dot segments cannot leave the base dir",
			bucket:         "mybucket",
			baseDir:        "home/imagor",
			image:          "../other/photo.jpg",
			expectedBucket: "mybucket",
			expectedOk:     false,
		},
		{
			name:           "dot segments inside the base dir are refused",
			bucket:         "mybucket",
			baseDir:        "home/imagor",
			image:          "sub/../photo.jpg",
			expectedBucket: "mybucket",
			expectedOk:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := aws.Config{
				Region: "us-east-1",
			}
			var opts []Option
			if tt.baseURI != "" {
				opts = append(opts, WithPathPrefix(tt.baseURI))
			}
			if tt.baseDir != "" {
				opts = append(opts, WithBaseDir(tt.baseDir))
			}
			opts = append(opts, WithSafeChars(tt.safeChars))
			s := New(cfg, tt.bucket, opts...)
			res, ok := s.Path(tt.image)
			if res != tt.expectedPath || ok != tt.expectedOk || s.Bucket != tt.expectedBucket {
				t.Errorf("= %s,%s,%v want %s,%s,%v", tt.bucket, res, ok, tt.expectedBucket, tt.expectedPath, tt.expectedOk)
			}
		})
	}
}

func fakeS3Server() *httptest.Server {
	backend := s3mem.New()
	faker := gofakes3.New(backend)
	return httptest.NewServer(faker.Server())
}

func fakeS3Config(ts *httptest.Server, bucket string) aws.Config {
	cfg := aws.Config{
		Region:      "eu-central-1",
		Credentials: credentials.NewStaticCredentialsProvider("YOUR-ACCESSKEYID", "YOUR-SECRETACCESSKEY", ""),
	}
	// Create S3 client with test server endpoint
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(ts.URL)
		o.UsePathStyle = true
	})
	// Create a new bucket
	_, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{
		Bucket: aws.String(bucket),
	})
	if err != nil {
		panic(err)
	}
	return cfg
}

func TestCRUD(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	var err error
	ctx := context.Background()
	r := (&http.Request{}).WithContext(ctx)
	s := New(fakeS3Config(ts, "test"), "test", WithPathPrefix("/foo"), WithACL("public-read"), WithEndpoint(ts.URL), WithForcePathStyle(true))

	_, err = s.Get(r, "/bar/fooo/asdf")
	assert.Equal(t, imagor.ErrInvalid, err)

	_, err = s.Stat(ctx, "/bar/fooo/asdf")
	assert.Equal(t, imagor.ErrInvalid, err)

	assert.ErrorIs(t, s.Put(ctx, "/bar/fooo/asdf", imagor.NewBlobFromBytes([]byte("bar"))), imagor.ErrInvalid)

	assert.Equal(t, imagor.ErrInvalid, s.Delete(ctx, "/bar/fooo/asdf"))

	b, err := s.Get(r, "/foo/fooo/asdf")
	_, err = b.ReadAll()
	assert.Equal(t, imagor.ErrNotFound, err)

	blob := imagor.NewBlobFromBytes([]byte("bar"))

	require.NoError(t, s.Put(ctx, "/foo/fooo/asdf", blob))

	stat, err := s.Stat(ctx, "/foo/fooo/asdf")
	require.NoError(t, err)
	assert.True(t, stat.ModifiedTime.Before(time.Now()))
	assert.NotEmpty(t, stat.ETag)

	b, err = s.Get(r, "/foo/fooo/asdf")
	require.NoError(t, err)
	buf, err := b.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "bar", string(buf))
	assert.NotEmpty(t, b.Stat)
	assert.Equal(t, stat.ModifiedTime, b.Stat.ModifiedTime)
	assert.NotEmpty(t, stat.ETag, b.Stat.ETag)

	err = s.Delete(ctx, "/foo/fooo/asdf")
	require.NoError(t, err)

	b, err = s.Get(r, "/foo/fooo/asdf")
	_, err = b.ReadAll()
	assert.Equal(t, imagor.ErrNotFound, err)

	_, err = s.Stat(ctx, "/foo/fooo/asdf")
	assert.Equal(t, imagor.ErrNotFound, err)

	require.NoError(t, s.Put(ctx, "/foo/boo/asdf", imagor.NewBlobFromBytes([]byte("bar"))))
}

func TestExpiration(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	var err error
	ctx := context.Background()
	s := New(fakeS3Config(ts, "test"), "test", WithExpiration(time.Second), WithEndpoint(ts.URL), WithForcePathStyle(true))

	b, _ := s.Get(&http.Request{}, "/foo/bar/asdf")
	_, err = b.ReadAll()
	assert.Equal(t, imagor.ErrNotFound, err)
	blob := imagor.NewBlobFromBytes([]byte("bar"))
	require.NoError(t, s.Put(ctx, "/foo/bar/asdf", blob))
	b, err = s.Get(&http.Request{}, "/foo/bar/asdf")
	require.NoError(t, err)
	buf, err := b.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "bar", string(buf))

	time.Sleep(time.Second)
	b, _ = s.Get(&http.Request{}, "/foo/bar/asdf")
	_, err = b.ReadAll()
	require.ErrorIs(t, err, imagor.ErrExpired)
}

func TestPut_WithTagging(t *testing.T) {
	var receivedTagging string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedTagging = r.Header.Get("X-Amz-Tagging")
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	ctx := context.Background()
	s := New(
		aws.Config{
			Region:      "eu-central-1",
			Credentials: credentials.NewStaticCredentialsProvider("YOUR-ACCESSKEYID", "YOUR-SECRETACCESSKEY", ""),
		},
		"test",
		WithTagging("lifecycle=generated&source=imagor"),
		WithEndpoint(ts.URL),
		WithForcePathStyle(true),
	)

	require.NoError(t, s.Put(ctx, "/foo/bar.png", imagor.NewBlobFromBytes([]byte("bar"))))
	assert.Equal(t, "lifecycle=generated&source=imagor", receivedTagging)
}

func TestPut_RetryableError_SucceedsViaSeekableBody(t *testing.T) {
	var puts int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			// First PUT attempt returns a retryable 500 so the AWS SDK retries.
			// A non-seekable Body cannot be rewound for the retry; a seekable one can.
			if atomic.AddInt32(&puts, 1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("ETag", `"etag"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	s := New(
		aws.Config{
			Region:      "eu-central-1",
			Credentials: credentials.NewStaticCredentialsProvider("KEY", "SECRET", ""),
		},
		"test",
		WithEndpoint(ts.URL),
		WithForcePathStyle(true),
	)

	// A loader-sourced original is a non-seekable stream; emulate it (io.NopCloser
	// over a bytes.Reader is an io.ReadCloser but NOT an io.Seeker).
	data := []byte("ORIGINAL-BYTES-0123456789-abcdefghij")
	blob := imagor.NewBlob(func() (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
	})

	require.NoError(t, s.Put(context.Background(), "/orig/pic.jpg", blob))
	assert.GreaterOrEqual(t, atomic.LoadInt32(&puts), int32(2), "expected the SDK to retry")
}

func TestWithEndpoint(t *testing.T) {
	tests := []struct {
		name             string
		endpoint         string
		expectedEndpoint string
	}{
		{
			name:             "valid endpoint",
			endpoint:         "https://s3.example.com",
			expectedEndpoint: "https://s3.example.com",
		},
		{
			name:             "valid endpoint with port",
			endpoint:         "http://localhost:9000",
			expectedEndpoint: "http://localhost:9000",
		},
		{
			name:             "empty endpoint",
			endpoint:         "",
			expectedEndpoint: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := aws.Config{
				Region: "us-east-1",
			}
			s := New(cfg, "test-bucket", WithEndpoint(tt.endpoint))
			assert.Equal(t, tt.expectedEndpoint, s.Endpoint)
		})
	}
}

func TestWithForcePathStyle(t *testing.T) {
	tests := []struct {
		name                   string
		forcePathStyle         bool
		expectedForcePathStyle bool
	}{
		{
			name:                   "force path style true",
			forcePathStyle:         true,
			expectedForcePathStyle: true,
		},
		{
			name:                   "force path style false",
			forcePathStyle:         false,
			expectedForcePathStyle: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := aws.Config{
				Region: "us-east-1",
			}
			s := New(cfg, "test-bucket", WithForcePathStyle(tt.forcePathStyle))
			assert.Equal(t, tt.expectedForcePathStyle, s.ForcePathStyle)
		})
	}
}

func TestEndpointAndForcePathStyleIntegration(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	tests := []struct {
		name           string
		endpoint       string
		forcePathStyle bool
		bucketName     string
	}{
		{
			name:           "custom endpoint with force path style",
			endpoint:       ts.URL,
			forcePathStyle: true,
			bucketName:     "test-force-path",
		},
		{
			name:           "custom endpoint without force path style",
			endpoint:       ts.URL,
			forcePathStyle: false,
			bucketName:     "test-no-force-path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := aws.Config{
				Region:      "eu-central-1",
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			}

			// Create S3Storage with custom endpoint and force path style options
			s := New(cfg, tt.bucketName, WithEndpoint(tt.endpoint), WithForcePathStyle(tt.forcePathStyle))

			// Verify the options are set correctly
			assert.Equal(t, tt.endpoint, s.Endpoint)
			assert.Equal(t, tt.forcePathStyle, s.ForcePathStyle)

			// Verify the S3 client is created (this tests that the options don't break client creation)
			assert.NotNil(t, s.Client)

			// Test basic functionality with the configured client
			ctx := context.Background()

			// Create bucket for this test
			_, err := s.Client.CreateBucket(ctx, &s3.CreateBucketInput{
				Bucket: aws.String(tt.bucketName),
			})
			require.NoError(t, err)

			// Test basic CRUD operations work with the custom configuration
			blob := imagor.NewBlobFromBytes([]byte("test-data"))
			err = s.Put(ctx, "/test-key", blob)
			require.NoError(t, err)

			// Verify we can retrieve the data
			r := (&http.Request{}).WithContext(ctx)
			retrievedBlob, err := s.Get(r, "/test-key")
			require.NoError(t, err)

			data, err := retrievedBlob.ReadAll()
			require.NoError(t, err)
			assert.Equal(t, "test-data", string(data))

			// Clean up
			err = s.Delete(ctx, "/test-key")
			require.NoError(t, err)
		})
	}
}

func TestWithEndpointEmptyString(t *testing.T) {
	cfg := aws.Config{
		Region: "us-east-1",
	}
	s := New(cfg, "test-bucket")
	originalEndpoint := s.Endpoint
	WithEndpoint("")(s)
	assert.Equal(t, originalEndpoint, s.Endpoint)
}

func TestWithForcePathStyleDefault(t *testing.T) {
	cfg := aws.Config{
		Region: "us-east-1",
	}
	s := New(cfg, "test-bucket")
	assert.False(t, s.ForcePathStyle) // Default should be false
	s2 := New(cfg, "test-bucket", WithForcePathStyle(true))
	assert.True(t, s2.ForcePathStyle)
}

func TestWithStorageClass(t *testing.T) {
	tests := []struct {
		name          string
		storageClass  string
		expectedClass string
	}{
		{
			name:          "valid storage class",
			storageClass:  "GLACIER",
			expectedClass: "GLACIER",
		},
		{
			name:          "invalid storage class falls back to STANDARD",
			storageClass:  "NOT_A_CLASS",
			expectedClass: "STANDARD",
		},
		{
			name:          "empty storage class falls back to STANDARD",
			storageClass:  "",
			expectedClass: "STANDARD",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := aws.Config{Region: "us-east-1"}
			s := New(cfg, "test-bucket", WithStorageClass(tt.storageClass))
			assert.Equal(t, tt.expectedClass, s.StorageClass)
		})
	}
}

func TestWithTaggingOption(t *testing.T) {
	tests := []struct {
		name            string
		tagging         string
		initialTagging  string
		expectedTagging string
	}{
		{
			name:            "valid tagging is set",
			tagging:         "foo=bar&source=imagor",
			initialTagging:  "",
			expectedTagging: "foo=bar&source=imagor",
		},
		{
			name:            "whitespace only does not overwrite",
			tagging:         "   ",
			initialTagging:  "keep=this",
			expectedTagging: "keep=this",
		},
		{
			name:            "invalid query string does not overwrite",
			tagging:         "%zz",
			initialTagging:  "keep=this",
			expectedTagging: "keep=this",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &S3Storage{Tagging: tt.initialTagging}
			WithTagging(tt.tagging)(s)
			assert.Equal(t, tt.expectedTagging, s.Tagging)
		})
	}
}

func TestWildcardBucket_Path(t *testing.T) {
	tests := []struct {
		name           string
		image          string
		expectedBucket string
		expectedKey    string
		expectedOk     bool
	}{
		{
			name:           "extracts bucket and key from path",
			image:          "mysite-test/images/photo.jpg",
			expectedBucket: "mysite-test",
			expectedKey:    "images/photo.jpg",
			expectedOk:     true,
		},
		{
			name:           "strips leading slash",
			image:          "/mysite-prod/assets/logo.png",
			expectedBucket: "mysite-prod",
			expectedKey:    "assets/logo.png",
			expectedOk:     true,
		},
		{
			name:           "deep nested key",
			image:          "/my-bucket/a/b/c/image.jpg",
			expectedBucket: "my-bucket",
			expectedKey:    "a/b/c/image.jpg",
			expectedOk:     true,
		},
		{
			name:       "no slash — invalid",
			image:      "no-slash-here",
			expectedOk: false,
		},
		{
			name:       "empty bucket segment — invalid",
			image:      "//photo.jpg",
			expectedOk: false,
		},
	}
	cfg := aws.Config{Region: "us-east-1"}
	s := New(cfg, "*")
	assert.Equal(t, "*", s.Bucket)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, key, ok := s.resolve(tt.image)
			assert.Equal(t, tt.expectedOk, ok)
			if tt.expectedOk {
				assert.Equal(t, tt.expectedBucket, bucket)
				assert.Equal(t, tt.expectedKey, key)
			}
		})
	}
}

func TestWildcardBucket_CRUD(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	ctx := context.Background()
	r := (&http.Request{}).WithContext(ctx)

	cfg := fakeS3Config(ts, "bucket-a")
	// Also create bucket-b in the same fake server
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(ts.URL)
		o.UsePathStyle = true
	})
	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("bucket-b")})
	require.NoError(t, err)

	s := New(cfg, "*", WithEndpoint(ts.URL), WithForcePathStyle(true))
	assert.Equal(t, "*", s.Bucket)

	// Invalid: no slash
	_, err = s.Get(r, "no-slash")
	assert.Equal(t, imagor.ErrInvalid, err)

	// Not found in bucket-a
	b, _ := s.Get(r, "/bucket-a/images/photo.jpg")
	_, err = b.ReadAll()
	assert.Equal(t, imagor.ErrNotFound, err)

	// Put into bucket-a
	require.NoError(t, s.Put(ctx, "/bucket-a/images/photo.jpg", imagor.NewBlobFromBytes([]byte("hello-a"))))

	// Get from bucket-a
	b, err = s.Get(r, "/bucket-a/images/photo.jpg")
	require.NoError(t, err)
	buf, err := b.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "hello-a", string(buf))

	// Put into bucket-b
	require.NoError(t, s.Put(ctx, "/bucket-b/images/photo.jpg", imagor.NewBlobFromBytes([]byte("hello-b"))))

	// Get from bucket-b — different bucket, different content
	b, err = s.Get(r, "/bucket-b/images/photo.jpg")
	require.NoError(t, err)
	buf, err = b.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "hello-b", string(buf))

	// Stat bucket-a
	stat, err := s.Stat(ctx, "/bucket-a/images/photo.jpg")
	require.NoError(t, err)
	assert.NotEmpty(t, stat.ETag)

	// Delete from bucket-a
	require.NoError(t, s.Delete(ctx, "/bucket-a/images/photo.jpg"))
	b, _ = s.Get(r, "/bucket-a/images/photo.jpg")
	_, err = b.ReadAll()
	assert.Equal(t, imagor.ErrNotFound, err)
}

func TestWildcardBucket_ResultCRUDUsesSourceBucket(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	ctx := context.Background()
	r := (&http.Request{}).WithContext(ctx)

	cfg := fakeS3Config(ts, "bucket-a")
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(ts.URL)
		o.UsePathStyle = true
	})
	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("bucket-b")})
	require.NoError(t, err)

	s := New(cfg, "*", WithEndpoint(ts.URL), WithForcePathStyle(true))
	resultKey := "/1600x0/filters:format(webp)/bucket-b/images/photo.jpg"
	sourceKey := "/bucket-b/images/photo.jpg"
	ctx = imagor.ContextWithSourceImageKey(ctx, sourceKey)
	r = r.WithContext(ctx)
	bucket, storedKey, ok := s.resolveRequest(ctx, resultKey)
	require.True(t, ok)
	assert.Equal(t, "bucket-b", bucket)

	require.NoError(t, s.Put(ctx, resultKey, imagor.NewBlobFromBytes([]byte("result-b"))))

	b, err := s.Get(r, resultKey)
	require.NoError(t, err)
	buf, err := b.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "result-b", string(buf))

	stat, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(storedKey),
	})
	require.NoError(t, err)
	assert.NotNil(t, stat)

	require.NoError(t, s.Delete(ctx, resultKey))
	_, err = client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(storedKey),
	})
	require.Error(t, err)
}

func TestWildcardBucket_ResolveRequest(t *testing.T) {
	cfg := aws.Config{Region: "us-east-1"}
	s := New(cfg, "*", WithPathPrefix("/cache"))

	t.Run("falls back to image path without source context", func(t *testing.T) {
		bucket, key, ok := s.resolveRequest(context.Background(), "/bucket-a/cache/result.webp")
		require.True(t, ok)
		assert.Equal(t, "bucket-a", bucket)
		assert.Equal(t, "result.webp", key)
	})

	t.Run("uses source path from context", func(t *testing.T) {
		ctx := imagor.ContextWithSourceImageKey(context.Background(), "/bucket-b/cache/source/image.jpg")
		bucket, key, ok := s.resolveRequest(ctx, "/cache/processed/result.webp")
		require.True(t, ok)
		assert.Equal(t, "bucket-b", bucket)
		assert.Equal(t, "processed/result.webp", key)
	})

	t.Run("fails when source path in context is invalid", func(t *testing.T) {
		ctx := imagor.ContextWithSourceImageKey(context.Background(), "invalid-source")
		_, _, ok := s.resolveRequest(ctx, "/cache/processed/result.webp")
		assert.False(t, ok)
	})

	t.Run("fails when result key does not match path prefix", func(t *testing.T) {
		ctx := imagor.ContextWithSourceImageKey(context.Background(), "/bucket-b/cache/source/image.jpg")
		_, _, ok := s.resolveRequest(ctx, "/other/processed/result.webp")
		assert.False(t, ok)
	})
}

func TestLocalstackCompatibility(t *testing.T) {
	cfg := aws.Config{
		Region: "us-east-1",
	}

	tests := []struct {
		name    string
		bucket  string
		baseDir string
		baseURI string
		image   string
	}{
		{
			name:    "root base dir with simple path",
			bucket:  "test-bucket",
			baseDir: "/",
			image:   "/my-image.jpg",
		},
		{
			name:    "nested base dir with simple path",
			bucket:  "test-bucket",
			baseDir: "/images",
			image:   "/my-image.jpg",
		},
		{
			name:    "root base dir with base URI",
			bucket:  "test-bucket",
			baseDir: "/",
			baseURI: "/api/v1",
			image:   "/api/v1/my-image.jpg",
		},
		{
			name:    "complex path with multiple segments",
			bucket:  "test-bucket",
			baseDir: "/storage/images",
			baseURI: "/uploads",
			image:   "/uploads/user/123/profile.jpg",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []Option
			if tt.baseDir != "" {
				opts = append(opts, WithBaseDir(tt.baseDir))
			}
			if tt.baseURI != "" {
				opts = append(opts, WithPathPrefix(tt.baseURI))
			}

			s := New(cfg, tt.bucket, opts...)
			path, ok := s.Path(tt.image)

			// Verify the path is valid
			require.True(t, ok, "Path should be valid")

			// Critical test: ensure no leading slash for Localstack compatibility
			if len(path) > 0 {
				assert.NotEqual(t, '/', path[0], "Path should not start with leading slash for Localstack compatibility: %s", path)
			}

			// Verify path is not empty (unless it's a root case)
			assert.NotEmpty(t, path, "Path should not be empty")
		})
	}
}

func TestPut_UnknownSize(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	ctx := context.Background()
	r := (&http.Request{}).WithContext(ctx)
	s := New(fakeS3Config(ts, "test"), "test", WithEndpoint(ts.URL), WithForcePathStyle(true))

	// A loader reports size 0 when the origin sends no Content-Length (chunked response).
	blob := imagor.NewBlob(func() (io.ReadCloser, int64, error) {
		return io.NopCloser(strings.NewReader("chunked body")), 0, nil
	})
	require.NoError(t, s.Put(ctx, "/foo/chunked", blob))

	b, err := s.Get(r, "/foo/chunked")
	require.NoError(t, err)
	buf, err := b.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "chunked body", string(buf))
}

func TestPutRejectsShortBody(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()
	s := New(fakeS3Config(ts, "test"), "test", WithPathPrefix("/foo"), WithEndpoint(ts.URL), WithForcePathStyle(true))
	ctx := context.Background()

	body := []byte(strings.Repeat("x", 4096))
	// Sends 2 KB while declaring 4 KB: the transport rejects it, so no object
	// is ever created.
	blob := imagor.NewBlob(func() (io.ReadCloser, int64, error) {
		return io.NopCloser(strings.NewReader(string(body[:2048]))), int64(len(body)), nil
	})

	assert.Error(t, s.Put(ctx, "/foo/short", blob))
	_, err := s.Stat(ctx, "/foo/short")
	assert.ErrorIs(t, err, imagor.ErrNotFound)
}

func TestContentMD5FromETag(t *testing.T) {
	assert.Equal(t, "d41d8cd98f00b204e9800998ecf8427e", contentMD5FromETag(`"d41d8cd98f00b204e9800998ecf8427e"`))
	assert.Equal(t, "d41d8cd98f00b204e9800998ecf8427e", contentMD5FromETag(`"D41D8CD98F00B204E9800998ECF8427E"`))
	assert.Empty(t, contentMD5FromETag(`"d41d8cd98f00b204e9800998ecf8427e-3"`))
	assert.Empty(t, contentMD5FromETag(`"abc"`))
	assert.Empty(t, contentMD5FromETag(""))
}

func TestCRUDContentMD5(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()
	ctx := context.Background()
	r := (&http.Request{}).WithContext(ctx)
	s := New(fakeS3Config(ts, "test"), "test", WithEndpoint(ts.URL), WithForcePathStyle(true))
	require.NoError(t, s.Put(ctx, "/foo/md5", imagor.NewBlobFromBytes([]byte("bar"))))

	stat, err := s.Stat(ctx, "/foo/md5")
	require.NoError(t, err)
	assert.Equal(t, "37b51d194a7513e45b56f6524f2d51f2", stat.ContentMD5)

	b, err := s.Get(r, "/foo/md5")
	require.NoError(t, err)
	_, err = b.ReadAll()
	require.NoError(t, err)
	require.NotNil(t, b.Stat)
	assert.Equal(t, "37b51d194a7513e45b56f6524f2d51f2", b.Stat.ContentMD5)
}

func TestFixedBucketResultPrefixIgnoresSourcePrefix(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()
	ctx := imagor.ContextWithSourceImageKey(context.Background(), "https://example.com/source.jpg")
	s := New(fakeS3Config(ts, "test"), "test", WithPathPrefix("/cache"),
		WithEndpoint(ts.URL), WithForcePathStyle(true))
	const key = "/cache/processed.webp"
	require.NoError(t, s.Put(ctx, key, imagor.NewBlobFromBytes([]byte("processed"))))
	blob, err := s.Get((&http.Request{}).WithContext(ctx), key)
	require.NoError(t, err)
	body, err := blob.ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "processed", string(body))
	stat, err := s.Stat(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(len(body)), stat.Size)
	require.ErrorIs(t, s.Put(ctx, "/outside.webp", imagor.NewBlobFromBytes(body)), imagor.ErrInvalid)
	require.NoError(t, s.Delete(ctx, key))
	_, err = s.Stat(ctx, key)
	require.ErrorIs(t, err, imagor.ErrNotFound)
}

func TestS3Storage_ListPaginationAndBatchDelete(t *testing.T) {
	allKeys := []string{
		"dir/foo.00000000000000000001_100x100.webp",
		"dir/foo.00000000000000000002_200x200.webp",
		"dir/foo.00000000000000000003.json",
		"dir/foo.00000000000000000004_400x400.jpg",
		"dir/foo.00000000000000000005_500x500.jpg",
	}

	var listCalls atomic.Int32
	var deleteBatches atomic.Int32
	var deletedKeys []string

	type deleteXML struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			listCalls.Add(1)
			prefix := r.URL.Query().Get("prefix")
			token := r.URL.Query().Get("continuation-token")
			start := 0
			if token != "" {
				start, _ = strconv.Atoi(token)
			}
			var matched []string
			for _, k := range allKeys {
				if strings.HasPrefix(k, prefix) {
					matched = append(matched, k)
				}
			}
			// Force small 2-item pages to exercise multi-page continuation.
			const pageSize = 2
			end := start + pageSize
			isTrunc := true
			nextTok := ""
			if end >= len(matched) {
				end = len(matched)
				isTrunc = false
			} else {
				nextTok = strconv.Itoa(end)
			}
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
			b.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			b.WriteString(`<Name>test</Name>`)
			b.WriteString(`<Prefix>` + prefix + `</Prefix>`)
			b.WriteString(fmt.Sprintf(`<KeyCount>%d</KeyCount>`, end-start))
			b.WriteString(fmt.Sprintf(`<IsTruncated>%v</IsTruncated>`, isTrunc))
			if nextTok != "" {
				b.WriteString(`<NextContinuationToken>` + nextTok + `</NextContinuationToken>`)
			}
			for _, k := range matched[start:end] {
				b.WriteString(`<Contents><Key>` + k + `</Key></Contents>`)
			}
			b.WriteString(`</ListBucketResult>`)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(b.String()))
			return
		}

		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			deleteBatches.Add(1)
			body, _ := io.ReadAll(r.Body)
			var req deleteXML
			require.NoError(t, xml.Unmarshal(body, &req))
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
			b.WriteString(`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			for _, o := range req.Objects {
				switch o.Key {
				case "missing-key":
					b.WriteString(`<Error><Key>missing-key</Key><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
				case "denied-key":
					b.WriteString(`<Error><Key>denied-key</Key><Code>AccessDenied</Code><Message>access denied</Message></Error>`)
				default:
					deletedKeys = append(deletedKeys, o.Key)
					b.WriteString(`<Deleted><Key>` + o.Key + `</Key></Deleted>`)
				}
			}
			b.WriteString(`</DeleteResult>`)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(b.String()))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	cfg := aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""),
	}
	s := New(cfg, "test", WithEndpoint(ts.URL), WithForcePathStyle(true))
	ctx := context.Background()

	norm, ok := s.NormalizeKey("dir/foo.")
	require.True(t, ok)
	assert.Equal(t, "dir/foo.", norm)

	// Full paginated list across 3 pages.
	keys, truncated, err := s.List(ctx, "dir/foo.", 10)
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Equal(t, allKeys, keys)
	assert.Equal(t, int32(3), listCalls.Load())

	// Truncated list when maxItems < total.
	keysCap, truncatedCap, err := s.List(ctx, "dir/foo.", 3)
	require.NoError(t, err)
	assert.True(t, truncatedCap)
	assert.Equal(t, allKeys[:3], keysCap)

	// Batch DeleteObjects with >1000 keys (verifies 2 batches), absent, and error handling.
	batchKeys := make([]string, 0, 1005)
	for i := 0; i < 1003; i++ {
		batchKeys = append(batchKeys, fmt.Sprintf("dir/k-%04d", i))
	}
	batchKeys = append(batchKeys, "missing-key", "denied-key")

	absent, errs := s.DeleteKeys(ctx, batchKeys)
	assert.Equal(t, int32(2), deleteBatches.Load())
	assert.Len(t, deletedKeys, 1003)
	assert.True(t, absent["missing-key"])
	assert.NotContains(t, errs, "missing-key")
	require.Contains(t, errs, "denied-key")
	assert.Contains(t, errs["denied-key"].Error(), "access denied")
}

func TestS3Storage_WildcardListAndDeleteKeys(t *testing.T) {
	ts := fakeS3Server()
	defer ts.Close()

	ctx := context.Background()
	cfg := fakeS3Config(ts, "bkt-wild")
	s := New(cfg, "*", WithEndpoint(ts.URL), WithForcePathStyle(true))

	srcCtx := imagor.ContextWithSourceImageKey(ctx, "bkt-wild/dir/photo.jpg")
	k1 := "bkt-wild/dir/photo.0123456789abcdef0123_200x200.webp"
	k2 := "bkt-wild/dir/photo.fedcba9876543210abcd.json"
	require.NoError(t, s.Put(srcCtx, k1, imagor.NewBlobFromBytes([]byte("r1"))))
	require.NoError(t, s.Put(srcCtx, k2, imagor.NewBlobFromBytes([]byte("r2"))))

	keys, truncated, err := s.List(srcCtx, "bkt-wild/dir/photo.", 10)
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.ElementsMatch(t, []string{k1, k2}, keys)

	absent, errs := s.DeleteKeys(srcCtx, keys)
	assert.Empty(t, absent)
	assert.Empty(t, errs)

	keysAfter, _, err := s.List(srcCtx, "bkt-wild/dir/photo.", 10)
	require.NoError(t, err)
	assert.Empty(t, keysAfter)
}
