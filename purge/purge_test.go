package purge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/cshum/imagor"
	"github.com/cshum/imagor/config"
	"github.com/cshum/imagor/imagorpath"
	"github.com/cshum/imagor/purge"
	"github.com/cshum/imagor/storage/filestorage"
	"github.com/cshum/imagor/storage/s3storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyCacheProcessor struct {
	mu      sync.Mutex
	evicted []string
}

func (p *spyCacheProcessor) Startup(context.Context) error  { return nil }
func (p *spyCacheProcessor) Shutdown(context.Context) error { return nil }
func (p *spyCacheProcessor) Process(context.Context, *imagor.Blob, imagorpath.Params, imagor.LoadFunc) (*imagor.Blob, error) {
	return nil, nil
}
func (p *spyCacheProcessor) DeleteFromCache(key string) {
	p.mu.Lock()
	p.evicted = append(p.evicted, key)
	p.mu.Unlock()
}
func (p *spyCacheProcessor) Evicted() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.evicted))
	copy(out, p.evicted)
	return out
}

func doPurgeReq(t *testing.T, handler http.Handler, method, path, token, contentType string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func TestPurgeServer_AuthMethodsValidationAndFailFast(t *testing.T) {
	app := imagor.New()
	srv := purge.New(app, purge.WithAddr("127.0.0.1:0"), purge.WithToken("secret-token"))

	t.Run("fail-fast Startup without token", func(t *testing.T) {
		noTok := purge.New(app, purge.WithAddr("127.0.0.1:0"))
		err := noTok.Startup(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "token")
	})

	t.Run("config.CreateServer fail-fast without token", func(t *testing.T) {
		assert.Panics(t, func() {
			config.CreateServer([]string{"-imagor-purge-bind", "127.0.0.1:0"})
		})
	})

	t.Run("405 on GET and DELETE", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
			w := doPurgeReq(t, srv.Handler, method, "/purge", "secret-token", "application/json", nil)
			assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
			assert.Equal(t, http.MethodPost, w.Header().Get("Allow"))
		}
	})

	t.Run("404 on unknown route", func(t *testing.T) {
		w := doPurgeReq(t, srv.Handler, http.MethodPost, "/other", "secret-token", "application/json", []byte(`{"image":"a.jpg"}`))
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("401 without or with invalid Bearer token", func(t *testing.T) {
		body := []byte(`{"image":"a.jpg"}`)
		// Missing header
		w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "", "application/json", body)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Equal(t, "Bearer", w.Header().Get("WWW-Authenticate"))

		// Wrong token
		w = doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "wrong-token", "application/json", body)
		assert.Equal(t, http.StatusUnauthorized, w.Code)

		// Wrong auth scheme
		req := httptest.NewRequest(http.MethodPost, "/purge", bytes.NewReader(body))
		req.Header.Set("Authorization", "Basic secret-token")
		req.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400 on invalid image traversal and control bytes", func(t *testing.T) {
		badImages := []string{
			"",
			"   ",
			"../etc/passwd",
			"dir/../secret.jpg",
			"dir/%2E%2E/secret.jpg",
			"dir/%2e%2e/secret.jpg",
			`dir\..\secret.jpg`,
			"dir/bad\x00.jpg",
			"dir/bad\n.jpg",
			"dir/bad\x1f.jpg",
			"dir/bad\x7f.jpg",
			"/",
			".",
		}
		for _, img := range badImages {
			payload, _ := json.Marshal(map[string]any{"image": img})
			w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "secret-token", "application/json", payload)
			assert.Equal(t, http.StatusBadRequest, w.Code, "expected 400 for image %q", img)
		}

		// Invalid scope
		w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "secret-token", "application/json",
			[]byte(`{"image":"a.jpg","scope":"bogus"}`))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		// Invalid variant traversal
		w = doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "secret-token", "application/json",
			[]byte(`{"image":"a.jpg","variants":["200x200/../x.jpg"]}`))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		// Invalid JSON / trailing garbage
		w = doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "secret-token", "application/json",
			[]byte(`{"image":"a.jpg"}{"extra":1}`))
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("413 on body exceeding 64 KiB", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), purge.MaxBodyBytes+100)
		payload := append([]byte(`{"image":"`), big...)
		payload = append(payload, []byte(`"}`)...)
		w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "secret-token", "application/json", payload)
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	})

	t.Run("415 on non-JSON Content-Type", func(t *testing.T) {
		w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "secret-token", "text/plain", []byte(`{"image":"a.jpg"}`))
		assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
	})
}

func TestPurge_FileStorage_SizeAndSuffix(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		hasher imagorpath.ResultStorageHasher
	}{
		{name: "size", hasher: imagorpath.SizeSuffixResultStorageHasher},
		{name: "suffix", hasher: imagorpath.SuffixResultStorageHasher},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcDir := t.TempDir()
			resDir := t.TempDir()
			outsideDir := t.TempDir()

			srcStorage := filestorage.New(srcDir)
			resStorage := filestorage.New(resDir)
			cacheProc := &spyCacheProcessor{}

			app := imagor.New(
				imagor.WithStorages(srcStorage),
				imagor.WithResultStorages(resStorage),
				imagor.WithResultStoragePathStyle(tc.hasher),
				imagor.WithProcessors(cacheProc),
			)
			srv := purge.New(app, purge.WithToken("tok"))

			image := "photos/2026/foo.jpg"
			require.NoError(t, srcStorage.Put(ctx, image, imagor.NewBlobFromBytes([]byte("orig"))))

			// Generate real keys via the configured hasher (resized webp, meta json, original ext).
			k1 := tc.hasher.HashResult(imagorpath.Parse("800x600/filters:format(webp)/" + image))
			k2 := tc.hasher.HashResult(imagorpath.Parse("meta/" + image))
			k3 := tc.hasher.HashResult(imagorpath.Parse("200x0/" + image))
			for _, k := range []string{k1, k2, k3} {
				require.NoError(t, resStorage.Put(ctx, k, imagor.NewBlobFromBytes([]byte("res"))))
			}

			// Neighbor files that MUST NOT be matched or deleted.
			neighbors := []string{
				"photos/2026/foo.jpg",                                // same stem, not a result hash
				"photos/2026/foo.jpg.bak",                            // .bak suffix
				"photos/2026/foo_bar.0123456789abcdef0123.jpg",       // different stem with common prefix
				"photos/2026/foo.0123456789abcdef0123.jpg.tmp",       // extra trailing ext
				"photos/2026/foo.0123456789abcdef0123_100x100.jpg.1", // extra trailing ext
			}
			for _, n := range neighbors {
				require.NoError(t, resStorage.Put(ctx, n, imagor.NewBlobFromBytes([]byte("keep"))))
			}

			// Symlink matching the exact variant pattern MUST be ignored and untouched.
			outsideFile := filepath.Join(outsideDir, "outside.jpg")
			require.NoError(t, os.WriteFile(outsideFile, []byte("outside"), 0o600))
			symVariant := filepath.Join(resDir, "photos", "2026", "foo.aaaaaaaaaaaaaaaaaaaa_100x100.jpg")
			require.NoError(t, os.Symlink(outsideFile, symVariant))

			// 1) dry_run: true — finds source + 3 variants, deletes nothing, does NOT evict cache.
			body, _ := json.Marshal(purge.Request{Image: image, DryRun: true})
			w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
			require.Equal(t, http.StatusOK, w.Code)

			var dryResp purge.Response
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &dryResp))
			assert.True(t, dryResp.DryRun)
			require.NotNil(t, dryResp.Source)
			assert.True(t, dryResp.Source.Configured)
			assert.True(t, dryResp.Source.Found)
			assert.Equal(t, purge.StatusFound, dryResp.Source.Status)
			require.NotNil(t, dryResp.Results)
			assert.True(t, dryResp.Results.Configured)
			assert.True(t, dryResp.Results.ListSupported)
			assert.False(t, dryResp.Results.Truncated)
			assert.Len(t, dryResp.Results.Items, 3)
			for _, item := range dryResp.Results.Items {
				assert.Equal(t, purge.StatusFound, item.Status)
				assert.Equal(t, filepath.Base(item.Key), item.Name)
			}
			assert.Empty(t, cacheProc.Evicted())
			// Confirm files still exist on disk.
			_, err := srcStorage.Stat(ctx, image)
			require.NoError(t, err)
			for _, k := range []string{k1, k2, k3} {
				_, err := resStorage.Stat(ctx, k)
				require.NoError(t, err)
			}

			// 2) dry_run: false — deletes source + 3 variants, preserves neighbors and symlink, evicts cache.
			body, _ = json.Marshal(purge.Request{Image: image, DryRun: false})
			w = doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
			require.Equal(t, http.StatusOK, w.Code)

			var delResp purge.Response
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &delResp))
			assert.False(t, delResp.DryRun)
			assert.Equal(t, purge.StatusRemoved, delResp.Source.Status)
			assert.Len(t, delResp.Results.Items, 3)
			for _, item := range delResp.Results.Items {
				assert.Equal(t, purge.StatusRemoved, item.Status)
				assert.Equal(t, filepath.Base(item.Key), item.Name)
			}
			assert.Equal(t, []string{image}, cacheProc.Evicted())

			// Source and 3 results must be gone.
			_, err = srcStorage.Stat(ctx, image)
			assert.ErrorIs(t, err, imagor.ErrNotFound)
			for _, k := range []string{k1, k2, k3} {
				_, err := resStorage.Stat(ctx, k)
				assert.ErrorIs(t, err, imagor.ErrNotFound)
			}
			// Neighbors and symlink must still exist.
			for _, n := range neighbors {
				_, err := resStorage.Stat(ctx, n)
				require.NoError(t, err, "neighbor %s must not be deleted", n)
			}
			_, err = os.Lstat(symVariant)
			require.NoError(t, err)
			_, err = os.Stat(outsideFile)
			require.NoError(t, err)

			// 3) Second purge: source is absent, results empty.
			w = doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
			require.Equal(t, http.StatusOK, w.Code)
			var secondResp purge.Response
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &secondResp))
			assert.False(t, secondResp.Source.Found)
			assert.Equal(t, purge.StatusAbsent, secondResp.Source.Status)
			assert.Empty(t, secondResp.Results.Items)
		})
	}
}

func TestPurge_FileStorage_NoExtensionImage(t *testing.T) {
	ctx := context.Background()
	resDir := t.TempDir()
	resStorage := filestorage.New(resDir)
	app := imagor.New(
		imagor.WithResultStorages(resStorage),
		imagor.WithResultStoragePathStyle(imagorpath.SizeSuffixResultStorageHasher),
	)
	srv := purge.New(app, purge.WithToken("tok"))

	image := "example.com/noext"
	k1 := imagorpath.SizeSuffixResultStorageHasher.HashResult(imagorpath.Parse("200x100/" + image))
	k2 := imagorpath.SizeSuffixResultStorageHasher.HashResult(imagorpath.Parse("meta/" + image))
	require.NoError(t, resStorage.Put(ctx, k1, imagor.NewBlobFromBytes([]byte("r1"))))
	require.NoError(t, resStorage.Put(ctx, k2, imagor.NewBlobFromBytes([]byte("r2"))))
	require.NoError(t, resStorage.Put(ctx, "example.com/noext.txt", imagor.NewBlobFromBytes([]byte("keep"))))

	body, _ := json.Marshal(purge.Request{Image: image, Scope: purge.ScopeResults})
	w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)

	var resp purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Nil(t, resp.Source)
	require.NotNil(t, resp.Results)
	assert.Len(t, resp.Results.Items, 2)
	for _, item := range resp.Results.Items {
		assert.Equal(t, purge.StatusRemoved, item.Status)
	}
	_, err := resStorage.Stat(ctx, "example.com/noext.txt")
	require.NoError(t, err)
}

func TestPurge_S3Storage_PaginationTruncatedBatchDeleteAndAbsent(t *testing.T) {
	type deleteReqXML struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}

	var mu sync.Mutex
	objects := map[string][]byte{}
	var listCalls, deleteBatchCalls atomic.Int32
	const pageLimit = 2

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		_, key, _ := strings.Cut(p, "/")

		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			listCalls.Add(1)
			prefix := r.URL.Query().Get("prefix")
			token := r.URL.Query().Get("continuation-token")
			start := 0
			if token != "" {
				start, _ = strconv.Atoi(token)
			}
			mu.Lock()
			var matched []string
			for k := range objects {
				if strings.HasPrefix(k, prefix) {
					matched = append(matched, k)
				}
			}
			mu.Unlock()
			sort.Strings(matched)

			end := start + pageLimit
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
			b.WriteString(`<Name>bkt</Name>`)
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
			deleteBatchCalls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var req deleteReqXML
			require.NoError(t, xml.Unmarshal(raw, &req))
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
			b.WriteString(`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
			mu.Lock()
			for _, o := range req.Objects {
				if _, ok := objects[o.Key]; !ok {
					b.WriteString(`<Error><Key>` + o.Key + `</Key><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
					continue
				}
				delete(objects, o.Key)
				b.WriteString(`<Deleted><Key>` + o.Key + `</Key></Deleted>`)
			}
			mu.Unlock()
			b.WriteString(`</DeleteResult>`)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(b.String()))
			return
		}

		switch r.Method {
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[key] = data
			mu.Unlock()
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			mu.Lock()
			delete(objects, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	cfg := aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""),
	}
	// Source storage uses default escaping; result storage also uses default escaping with BaseDir.
	srcStore := s3storage.New(cfg, "bkt",
		s3storage.WithBaseDir("/orig"),
		s3storage.WithEndpoint(ts.URL),
		s3storage.WithForcePathStyle(true),
	)
	resStore := s3storage.New(cfg, "bkt",
		s3storage.WithBaseDir("/res"),
		s3storage.WithEndpoint(ts.URL),
		s3storage.WithForcePathStyle(true),
	)
	app := imagor.New(
		imagor.WithStorages(srcStore),
		imagor.WithResultStorages(resStore),
		imagor.WithResultStoragePathStyle(imagorpath.SizeSuffixResultStorageHasher),
	)

	image := "dir/фото [1].jpg"
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		k := imagorpath.SizeSuffixResultStorageHasher.HashResult(
			imagorpath.Parse(fmt.Sprintf("%dx%d/filters:format(webp)/%s", i*100, i*100, image)),
		)
		require.NoError(t, resStore.Put(ctx, k, imagor.NewBlobFromBytes([]byte("v"))))
	}
	// Neighbor that must survive.
	require.NoError(t, resStore.Put(ctx, "dir/фото [1].jpg.bak", imagor.NewBlobFromBytes([]byte("bak"))))

	// 1) maxItems=3 with 5 variants -> truncated=true, deletes first 3 via batch DeleteObjects.
	// Source was never uploaded -> status must be "absent" (not "removed").
	srvCap := purge.New(app, purge.WithToken("tok"), purge.WithMaxItems(3))
	body, _ := json.Marshal(purge.Request{Image: image})
	w := doPurgeReq(t, srvCap.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)

	var resp1 purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp1))
	require.NotNil(t, resp1.Source)
	assert.False(t, resp1.Source.Found)
	assert.Equal(t, purge.StatusAbsent, resp1.Source.Status)
	require.NotNil(t, resp1.Results)
	assert.True(t, resp1.Results.ListSupported)
	assert.True(t, resp1.Results.Truncated)
	assert.Len(t, resp1.Results.Items, 3)
	for _, it := range resp1.Results.Items {
		assert.Equal(t, purge.StatusRemoved, it.Status)
		assert.Contains(t, it.Key, "%D1%84%D0%BE%D1%82%D0%BE+%5B1%5D.")
		assert.NotEmpty(t, it.Name)
	}
	assert.GreaterOrEqual(t, listCalls.Load(), int32(2))
	assert.Equal(t, int32(1), deleteBatchCalls.Load())

	// 2) Second purge with larger maxItems removes the remaining 2 variants, keeps neighbor.
	srvFull := purge.New(app, purge.WithToken("tok"), purge.WithMaxItems(100))
	w = doPurgeReq(t, srvFull.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)
	var resp2 purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp2))
	assert.False(t, resp2.Results.Truncated)
	assert.Len(t, resp2.Results.Items, 2)

	// Neighbor still exists in S3.
	_, err := resStore.Stat(ctx, "dir/фото [1].jpg.bak")
	require.NoError(t, err)
}

func TestPurge_DigestFallbackWithVariants(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	resDir := t.TempDir()

	srcStore := filestorage.New(srcDir)
	resStore := filestorage.New(resDir)
	app := imagor.New(
		imagor.WithStorages(srcStore),
		imagor.WithResultStorages(resStore),
		imagor.WithStoragePathStyle(imagorpath.DigestStorageHasher),
		imagor.WithResultStoragePathStyle(imagorpath.DigestResultStorageHasher),
	)
	srv := purge.New(app, purge.WithToken("tok"))

	image := "dir/photo.jpg"
	srcKey := imagorpath.DigestStorageHasher.Hash(image)
	require.NoError(t, srcStore.Put(ctx, srcKey, imagor.NewBlobFromBytes([]byte("src"))))

	v1 := "200x200/dir/photo.jpg"
	v2 := "400x400/filters:format(webp)/dir/photo.jpg"
	v1Key := imagorpath.DigestResultStorageHasher.HashResult(imagorpath.Parse(v1))
	require.NoError(t, resStore.Put(ctx, v1Key, imagor.NewBlobFromBytes([]byte("v1"))))

	// dry_run: true
	body, _ := json.Marshal(purge.Request{
		Image:    image,
		DryRun:   true,
		Variants: []string{v1, v2},
	})
	w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)

	var dryResp purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &dryResp))
	assert.Equal(t, srcKey, dryResp.Source.Key)
	assert.Equal(t, purge.StatusFound, dryResp.Source.Status)
	assert.False(t, dryResp.Results.ListSupported)
	require.Len(t, dryResp.Results.Items, 2)
	assert.Equal(t, v1Key, dryResp.Results.Items[0].Key)
	assert.Equal(t, purge.StatusFound, dryResp.Results.Items[0].Status)
	assert.Equal(t, purge.StatusAbsent, dryResp.Results.Items[1].Status)

	// dry_run: false
	body, _ = json.Marshal(purge.Request{
		Image:    image,
		DryRun:   false,
		Variants: []string{v1, v2},
	})
	w = doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)

	var delResp purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &delResp))
	assert.Equal(t, purge.StatusRemoved, delResp.Source.Status)
	assert.False(t, delResp.Results.ListSupported)
	require.Len(t, delResp.Results.Items, 2)
	assert.Equal(t, purge.StatusRemoved, delResp.Results.Items[0].Status)
	assert.Equal(t, purge.StatusAbsent, delResp.Results.Items[1].Status)

	_, err := srcStore.Stat(ctx, srcKey)
	assert.ErrorIs(t, err, imagor.ErrNotFound)
	_, err = resStore.Stat(ctx, v1Key)
	assert.ErrorIs(t, err, imagor.ErrNotFound)
}

func TestPurge_OriginalFallbackWithVariants(t *testing.T) {
	ctx := context.Background()
	resDir := t.TempDir()
	resStore := filestorage.New(resDir)
	app := imagor.New(
		imagor.WithResultStorages(resStore),
		// nil ResultStoragePathStyle == "original"
	)
	srv := purge.New(app, purge.WithToken("tok"))

	v1 := "200x200/dir/photo.jpg"
	v2 := "300x300/dir/photo.jpg"
	require.NoError(t, resStore.Put(ctx, v1, imagor.NewBlobFromBytes([]byte("v1"))))

	body, _ := json.Marshal(purge.Request{
		Image:    "dir/photo.jpg",
		Scope:    purge.ScopeResults,
		Variants: []string{"/unsafe/" + v1, v2},
	})
	w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)

	var resp purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotNil(t, resp.Results)
	assert.False(t, resp.Results.ListSupported)
	require.Len(t, resp.Results.Items, 2)
	assert.Equal(t, v1, resp.Results.Items[0].Key)
	assert.Equal(t, "photo.jpg", resp.Results.Items[0].Name)
	assert.Equal(t, purge.StatusRemoved, resp.Results.Items[0].Status)
	assert.Equal(t, purge.StatusAbsent, resp.Results.Items[1].Status)
}

func TestPurge_S3BatchDeletePartialErrorAndAbsent(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bkt</Name>
  <Prefix>dir/pic.</Prefix>
  <KeyCount>3</KeyCount>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>dir/pic.00000000000000000001_100x100.webp</Key></Contents>
  <Contents><Key>dir/pic.00000000000000000002_200x200.webp</Key></Contents>
  <Contents><Key>dir/pic.00000000000000000003.json</Key></Contents>
</ListBucketResult>`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Deleted><Key>dir/pic.00000000000000000001_100x100.webp</Key></Deleted>
  <Error><Key>dir/pic.00000000000000000002_200x200.webp</Key><Code>NoSuchKey</Code><Message>gone</Message></Error>
  <Error><Key>dir/pic.00000000000000000003.json</Key><Code>AccessDenied</Code><Message>denied</Message></Error>
</DeleteResult>`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	cfg := aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", ""),
	}
	resStore := s3storage.New(cfg, "bkt", s3storage.WithEndpoint(ts.URL), s3storage.WithForcePathStyle(true))
	app := imagor.New(
		imagor.WithResultStorages(resStore),
		imagor.WithResultStoragePathStyle(imagorpath.SizeSuffixResultStorageHasher),
	)
	srv := purge.New(app, purge.WithToken("tok"))

	body, _ := json.Marshal(purge.Request{Image: "dir/pic.jpg", Scope: purge.ScopeResults})
	w := doPurgeReq(t, srv.Handler, http.MethodPost, "/purge", "tok", "application/json", body)
	require.Equal(t, http.StatusOK, w.Code)

	var resp purge.Response
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Results.Items, 3)
	assert.Equal(t, purge.StatusRemoved, resp.Results.Items[0].Status)
	assert.Equal(t, purge.StatusAbsent, resp.Results.Items[1].Status)
	assert.Empty(t, resp.Results.Items[1].Error)
	assert.Equal(t, purge.StatusError, resp.Results.Items[2].Status)
	assert.Contains(t, resp.Results.Items[2].Error, "denied")
}

func TestPurgeServer_LiveTCPLifecycle(t *testing.T) {
	dir := t.TempDir()
	store := filestorage.New(dir)
	require.NoError(t, store.Put(context.Background(), "pic.jpg", imagor.NewBlobFromBytes([]byte("x"))))

	app := imagor.New(imagor.WithStorages(store))
	srv := purge.New(app, purge.WithAddr("127.0.0.1:0"), purge.WithToken("live-tok"))
	require.NoError(t, srv.Startup(context.Background()))
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})

	req, err := http.NewRequest(http.MethodPost, "http://"+srv.BoundAddr()+"/purge",
		strings.NewReader(`{"image":"pic.jpg","dry_run":true}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer live-tok")
	req.Header.Set("Content-Type", "application/json")

	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)

	var out purge.Response
	require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
	assert.Equal(t, purge.StatusFound, out.Source.Status)
}
