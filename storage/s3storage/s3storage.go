package s3storage

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/cshum/imagor"
	"github.com/cshum/imagor/imagorpath"
)

// S3Storage AWS S3 Storage implements imagor.Storage interface
type S3Storage struct {
	Client *s3.Client
	Bucket string

	BaseDir        string
	PathPrefix     string
	ACL            string
	Tagging        string
	SafeChars      string
	StorageClass   string
	Expiration     time.Duration
	Endpoint       string
	ForcePathStyle bool

	safeChars imagorpath.SafeChars
}

// New creates S3Storage
func New(cfg aws.Config, bucket string, options ...Option) *S3Storage {
	baseDir := "/"
	// Only extract baseDir from bucket path when not in wildcard mode
	if bucket != "*" {
		if idx := strings.Index(bucket, "/"); idx > -1 {
			baseDir = bucket[idx:]
			bucket = bucket[:idx]
		}
	}
	s := &S3Storage{
		Bucket: bucket,

		BaseDir:    baseDir,
		PathPrefix: "/",
	}
	for _, option := range options {
		option(s)
	}

	// Create S3 client with endpoint and path style options
	var s3Options []func(*s3.Options)
	if s.Endpoint != "" {
		s3Options = append(s3Options, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(s.Endpoint)
			o.DisableLogOutputChecksumValidationSkipped = true
		})
	}
	if s.ForcePathStyle {
		s3Options = append(s3Options, func(o *s3.Options) {
			o.UsePathStyle = true
		})
	}
	s.Client = s3.NewFromConfig(cfg, s3Options...)

	if s.SafeChars == "--" {
		s.safeChars = imagorpath.NewNoopSafeChars()
	} else {
		s.safeChars = imagorpath.NewSafeChars("!\"()*" + s.SafeChars)
		// https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html#object-key-guidelines-safe-characters
	}

	return s
}

// resolve returns the resolved (bucket, key, ok) for the given image path.
// When Bucket is "*", the first path segment is used as the bucket name and
// the remainder as the key — enabling dynamic bucket-from-path routing
// (compatible with tc_aws behaviour when TC_AWS_BUCKET is unset).
func (s *S3Storage) resolve(image string) (bucket, key string, ok bool) {
	if s.Bucket == "*" {
		// Strip leading slash, then split on first "/"
		trimmed := strings.TrimPrefix(image, "/")
		idx := strings.Index(trimmed, "/")
		if idx == -1 {
			// No slash — no key portion, treat as invalid
			return "", "", false
		}
		bucket = trimmed[:idx]
		rest := trimmed[idx:] // e.g. "/images/photo.jpg"
		if bucket == "" {
			return "", "", false
		}
		key, ok = s.pathFromNormalized(rest)
		return bucket, key, ok
	}
	key, ok = s.Path(image)
	return s.Bucket, key, ok
}

func (s *S3Storage) resolveRequest(ctx context.Context, image string) (bucket, key string, ok bool) {
	if source := imagor.SourceImageKeyFromContext(ctx); s.Bucket == "*" && source != "" {
		bucket, _, ok = s.resolve(source)
		if !ok {
			return "", "", false
		}
		key, ok = s.Path(image)
		if !ok {
			return "", "", false
		}
		return bucket, key, true
	}
	return s.resolve(image)
}

// pathFromNormalized computes the storage key from an already-slash-prefixed path,
// applying PathPrefix and BaseDir transformations.
func (s *S3Storage) pathFromNormalized(image string) (string, bool) {
	image = "/" + imagorpath.Normalize(strings.TrimPrefix(image, "/"), s.safeChars)
	if !strings.HasPrefix(image, s.PathPrefix) {
		return "", false
	}
	result, ok := imagorpath.ConfineJoin(s.BaseDir, strings.TrimPrefix(image, s.PathPrefix))
	if !ok {
		return "", false
	}
	return result, true
}

// Path transforms and validates image key for storage path
func (s *S3Storage) Path(image string) (string, bool) {
	image = "/" + imagorpath.Normalize(image, s.safeChars)
	if !strings.HasPrefix(image, s.PathPrefix) {
		return "", false
	}
	result, ok := imagorpath.ConfineJoin(s.BaseDir, strings.TrimPrefix(image, s.PathPrefix))
	if !ok {
		return "", false
	}
	return result, true
}

// Get implements imagor.Storage interface
func (s *S3Storage) Get(r *http.Request, image string) (*imagor.Blob, error) {
	ctx := r.Context()
	bucket, image, ok := s.resolveRequest(ctx, image)
	if !ok {
		return nil, imagor.ErrInvalid
	}
	var blob *imagor.Blob
	var once sync.Once
	blob = imagor.NewBlob(func() (io.ReadCloser, int64, error) {
		input := &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(image),
		}
		out, err := s.Client.GetObject(ctx, input)
		if err != nil {
			if isNotFoundError(err) {
				return nil, 0, imagor.ErrNotFound
			}
			return nil, 0, err
		}
		once.Do(func() {
			if out.ContentType != nil {
				blob.SetContentType(*out.ContentType)
			}
			if out.ContentLength != nil && out.ETag != nil && out.LastModified != nil {
				blob.Stat = &imagor.Stat{
					Size:         *out.ContentLength,
					ETag:         *out.ETag,
					ModifiedTime: *out.LastModified,
					ContentMD5:   contentMD5FromETag(*out.ETag),
				}
			}
		})
		if s.Expiration > 0 && out.LastModified != nil {
			if time.Since(*out.LastModified) > s.Expiration {
				return nil, 0, imagor.ErrExpired
			}
		}
		var size int64
		if out.ContentLength != nil {
			size = *out.ContentLength
		}
		return out.Body, size, nil
	})
	return blob, nil
}

// Put implements imagor.Storage interface
func (s *S3Storage) Put(ctx context.Context, image string, blob *imagor.Blob) error {
	bucket, image, ok := s.resolveRequest(ctx, image)
	if !ok {
		return imagor.ErrInvalid
	}
	// Seekable body: the AWS SDK must be able to seek the body - to compute the
	// signed payload hash over plain HTTP, and to rewind on a retryable error over
	// HTTPS (e.g. a connection reset from the SeaweedFS S3 gateway behind HAProxy).
	// NewReader() yields the raw non-seekable stream for loader-sourced originals,
	// so those fail with "request stream is not seekable". NewReadSeeker() buffers
	// into a seekable reader (seekstream) so both paths succeed and the object saves.
	reader, size, err := blob.NewReadSeeker()
	if err != nil {
		return err
	}
	defer func() {
		_ = reader.Close()
	}()
	if size <= 0 {
		// Determine the real length through the existing file-backed seeker.
		// Do not duplicate chunked originals into an unbounded memory buffer.
		if size, err = reader.Seek(0, io.SeekEnd); err != nil {
			return err
		}
		if _, err = reader.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}

	input := &s3.PutObjectInput{
		Body:          reader,
		Bucket:        aws.String(bucket),
		ContentType:   aws.String(blob.ContentType()),
		ContentLength: aws.Int64(size),
		Key:           aws.String(image),
		StorageClass:  types.StorageClass(s.StorageClass),
	}
	if s.ACL != "" {
		input.ACL = types.ObjectCannedACL(s.ACL)
	}
	if s.Tagging != "" {
		input.Tagging = aws.String(s.Tagging)
	}
	_, err = s.Client.PutObject(ctx, input)
	return err
}

// Delete implements imagor.Storage interface
func (s *S3Storage) Delete(ctx context.Context, image string) error {
	bucket, image, ok := s.resolveRequest(ctx, image)
	if !ok {
		return imagor.ErrInvalid
	}
	_, err := s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(image),
	})
	return err
}

// Stat implements imagor.Storage interface
func (s *S3Storage) Stat(ctx context.Context, image string) (stat *imagor.Stat, err error) {
	bucket, image, ok := s.resolveRequest(ctx, image)
	if !ok {
		return nil, imagor.ErrInvalid
	}
	input := &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(image),
	}
	head, err := s.Client.HeadObject(ctx, input)
	if err != nil {
		if isNotFoundError(err) {
			return nil, imagor.ErrNotFound
		}
		return nil, err
	}
	return &imagor.Stat{
		Size:         *head.ContentLength,
		ETag:         *head.ETag,
		ModifiedTime: *head.LastModified,
		ContentMD5:   contentMD5FromETag(aws.ToString(head.ETag)),
	}, nil
}

// NormalizeKey implements imagor.StorageLister. Returns the S3 object key for a
// logical key using this storage's safeChars, PathPrefix, and BaseDir rules.
func (s *S3Storage) NormalizeKey(key string) (string, bool) {
	return s.Path(key)
}

// List implements imagor.StorageLister using paginated ListObjectsV2 calls up
// to maxItems (truncated is true if more objects exist beyond maxItems).
func (s *S3Storage) List(ctx context.Context, prefix string, maxItems int) ([]string, bool, error) {
	bucket, s3Prefix, ok := s.resolveRequest(ctx, prefix)
	if !ok {
		return nil, false, imagor.ErrInvalid
	}
	var (
		keys              []string
		continuationToken *string
		truncated         bool
	)
	for {
		input := &s3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String(s3Prefix),
			ContinuationToken: continuationToken,
		}
		if maxItems > 0 {
			remaining := maxItems - len(keys)
			pageSize := remaining + 1
			if pageSize > 1000 {
				pageSize = 1000
			}
			input.MaxKeys = aws.Int32(int32(pageSize))
		}
		out, err := s.Client.ListObjectsV2(ctx, input)
		if err != nil {
			if isNotFoundError(err) {
				return nil, false, nil
			}
			return nil, false, err
		}
		for _, obj := range out.Contents {
			if obj.Key == nil {
				continue
			}
			if maxItems > 0 && len(keys) >= maxItems {
				return keys, true, nil
			}
			keys = append(keys, *obj.Key)
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil || *out.NextContinuationToken == "" {
			break
		}
		if maxItems > 0 && len(keys) >= maxItems {
			truncated = true
			break
		}
		continuationToken = out.NextContinuationToken
	}
	return keys, truncated, nil
}

const s3DeleteBatchSize = 1000

// DeleteKeys implements imagor.StorageBatchDeleter using batched DeleteObjects
// calls (up to 1000 keys per request).
func (s *S3Storage) DeleteKeys(ctx context.Context, keys []string) (absent map[string]bool, errs map[string]error) {
	absent = make(map[string]bool)
	errs = make(map[string]error)
	if len(keys) == 0 {
		return absent, errs
	}
	bucket := s.Bucket
	if s.Bucket == "*" {
		source := imagor.SourceImageKeyFromContext(ctx)
		b, _, ok := s.resolve(source)
		if !ok {
			for _, k := range keys {
				errs[k] = imagor.ErrInvalid
			}
			return absent, errs
		}
		bucket = b
	}
	for start := 0; start < len(keys); start += s3DeleteBatchSize {
		end := start + s3DeleteBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		objs := make([]types.ObjectIdentifier, len(batch))
		for i, k := range batch {
			objs[i] = types.ObjectIdentifier{Key: aws.String(k)}
		}
		out, err := s.Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(bucket),
			Delete: &types.Delete{
				Objects: objs,
				Quiet:   aws.Bool(false),
			},
		})
		if err != nil {
			if isNotFoundError(err) {
				for _, k := range batch {
					absent[k] = true
				}
				continue
			}
			for _, k := range batch {
				errs[k] = err
			}
			continue
		}
		for _, delErr := range out.Errors {
			k := aws.ToString(delErr.Key)
			code := aws.ToString(delErr.Code)
			if code == "NoSuchKey" || code == "NotFound" {
				absent[k] = true
				continue
			}
			msg := aws.ToString(delErr.Message)
			if msg == "" {
				msg = code
			}
			if msg == "" {
				msg = "s3 delete error"
			}
			errs[k] = errors.New(msg)
		}
	}
	return absent, errs
}

// contentMD5FromETag returns the hex md5 of the object content when the S3 ETag is
// a plain md5 (single part upload), empty for multipart "<hash>-<parts>" or other ETags
func contentMD5FromETag(etag string) string {
	sum := strings.ToLower(strings.Trim(etag, `"`))
	if len(sum) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return ""
	}
	return sum
}

// Helper function for not found errors
func isNotFoundError(err error) bool {
	var nsk *types.NoSuchKey
	var nbf *types.NoSuchBucket
	if errors.As(err, &nsk) || errors.As(err, &nbf) {
		return true
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		}
	}
	return false
}
