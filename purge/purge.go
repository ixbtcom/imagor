package purge

import (
	"context"
	"errors"
	"os"
	"path"
	"reflect"
	"regexp"
	"strings"

	"github.com/cshum/imagor"
	"github.com/cshum/imagor/imagorpath"
	"go.uber.org/zap"
)

const (
	// DefaultMaxItems is the default upper bound on listed/processed result
	// items per purge request.
	DefaultMaxItems = 2000

	// ScopeAll purges both source storage and result storage.
	ScopeAll = "all"
	// ScopeSource purges only source storage.
	ScopeSource = "source"
	// ScopeResults purges only result storage.
	ScopeResults = "results"

	// Item/source status values.
	StatusFound   = "found"
	StatusAbsent  = "absent"
	StatusRemoved = "removed"
	StatusError   = "error"
)

// resultSuffixRegex matches the suffix appended after "<stem>." by
// SuffixResultStorageHasher and SizeSuffixResultStorageHasher:
//
//	.<20 lowercase hex>[_<W>x<H>][.<ext>]
//
// including ".json" for /meta/ and no extension when the source image had none.
var resultSuffixRegex = regexp.MustCompile(`^[0-9a-f]{20}(?:_[0-9]+x[0-9]+)?(?:\.[A-Za-z0-9]+)?$`)

// Request is the JSON request payload for POST /purge.
type Request struct {
	Image    string   `json:"image"`
	DryRun   bool     `json:"dry_run"`
	Scope    string   `json:"scope"`
	Variants []string `json:"variants"`
}

// Response is the JSON response payload for POST /purge.
type Response struct {
	Image   string         `json:"image"`
	DryRun  bool           `json:"dry_run"`
	Source  *SourceResult  `json:"source,omitempty"`
	Results *ResultsResult `json:"results,omitempty"`
}

// SourceResult describes the source storage purge outcome.
type SourceResult struct {
	Configured bool   `json:"configured"`
	Key        string `json:"key,omitempty"`
	Found      bool   `json:"found"`
	Status     string `json:"status,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ResultsResult describes the result storage purge outcome.
type ResultsResult struct {
	Configured    bool         `json:"configured"`
	ListSupported bool         `json:"list_supported"`
	Truncated     bool         `json:"truncated"`
	Items         []ResultItem `json:"items"`
	Error         string       `json:"error,omitempty"`
}

// ResultItem describes the purge outcome for one result storage entry.
type ResultItem struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Execute runs a purge operation against app according to req.
// Validation errors are returned as non-nil error (callers map them to 400).
func Execute(ctx context.Context, app *imagor.Imagor, req Request, maxItems int) (*Response, error) {
	if err := validateRequest(&req); err != nil {
		return nil, err
	}
	if maxItems <= 0 {
		maxItems = DefaultMaxItems
	}

	resp := &Response{
		Image:  req.Image,
		DryRun: req.DryRun,
	}

	if req.Scope == ScopeAll || req.Scope == ScopeSource {
		resp.Source = purgeSource(ctx, app, req.Image, req.DryRun)
	}

	if req.Scope == ScopeAll || req.Scope == ScopeResults {
		resp.Results = purgeResults(ctx, app, req, maxItems)
	}

	if !req.DryRun && app != nil {
		invalidateCaches(app, req.Image)
	}

	return resp, nil
}

func validateRequest(req *Request) error {
	if !isValidPath(req.Image) {
		return errors.New("invalid image path")
	}
	if req.Scope == "" {
		req.Scope = ScopeAll
	}
	switch req.Scope {
	case ScopeAll, ScopeSource, ScopeResults:
	default:
		return errors.New("invalid scope: must be all, source, or results")
	}
	for _, v := range req.Variants {
		if !isValidPath(v) {
			return errors.New("invalid variant path")
		}
	}
	return nil
}

// isValidPath rejects empty/whitespace-only paths, ASCII control bytes
// (0x00..0x1f, 0x7f), and path traversal segments ("..", "%2e%2e", backslashes).
func isValidPath(p string) bool {
	if p == "" || strings.TrimSpace(p) == "" {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return false
		}
	}
	slashed := strings.ReplaceAll(p, "\\", "/")
	if imagorpath.HasDotDot(slashed) {
		return false
	}
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." || strings.EqualFold(seg, "%2e%2e") {
			return false
		}
	}
	if imagorpath.HasDotDot(imagorpath.Normalize(slashed, imagorpath.NewNoopSafeChars())) {
		return false
	}
	if _, ok := imagorpath.ConfineJoin("/", slashed); !ok {
		return false
	}
	return true
}

func purgeSource(ctx context.Context, app *imagor.Imagor, image string, dryRun bool) *SourceResult {
	if app == nil || len(app.Storages) == 0 {
		return &SourceResult{Configured: false}
	}

	key := image
	if app.StoragePathStyle != nil {
		key = app.StoragePathStyle.Hash(image)
	}

	found, removed, errMsg := statAndDeleteKey(ctx, app.Storages, key, dryRun)
	res := &SourceResult{
		Configured: true,
		Key:        key,
		Found:      found,
	}
	switch {
	case errMsg != "":
		res.Status = StatusError
		res.Error = errMsg
	case dryRun:
		if found {
			res.Status = StatusFound
		} else {
			res.Status = StatusAbsent
		}
	default:
		if removed {
			res.Status = StatusRemoved
		} else {
			res.Status = StatusAbsent
		}
	}
	return res
}

func purgeResults(ctx context.Context, app *imagor.Imagor, req Request, maxItems int) *ResultsResult {
	res := &ResultsResult{
		Configured: app != nil && len(app.ResultStorages) > 0,
		Items:      []ResultItem{},
	}
	if !res.Configured {
		return res
	}

	suffixStyle := isSuffixOrSizeHasher(app.ResultStoragePathStyle)
	if suffixStyle {
		for _, st := range app.ResultStorages {
			if _, ok := st.(imagor.StorageLister); ok {
				res.ListSupported = true
				break
			}
		}
	}

	if res.ListSupported {
		purgeResultsByList(ctx, app, req, maxItems, res)
		return res
	}

	// Fallback for digest / original styles or storages without List support.
	variants := req.Variants
	if maxItems > 0 && len(variants) > maxItems {
		variants = variants[:maxItems]
		res.Truncated = true
	}
	for _, v := range variants {
		p := imagorpath.Parse(v)
		var resultKey string
		if app.ResultStoragePathStyle != nil {
			resultKey = app.ResultStoragePathStyle.HashResult(p)
		} else {
			if p.Path == "" {
				p.Path = imagorpath.GeneratePath(p)
			}
			resultKey = p.Path
		}
		sourceImage := p.Image
		if sourceImage == "" {
			sourceImage = req.Image
		}
		vCtx := imagor.ContextWithSourceImageKey(ctx, sourceImage)
		found, removed, errMsg := statAndDeleteKey(vCtx, app.ResultStorages, resultKey, req.DryRun)
		item := ResultItem{
			Key:  resultKey,
			Name: path.Base(resultKey),
		}
		switch {
		case errMsg != "":
			item.Status = StatusError
			item.Error = errMsg
		case req.DryRun:
			if found {
				item.Status = StatusFound
			} else {
				item.Status = StatusAbsent
			}
		default:
			if removed {
				item.Status = StatusRemoved
			} else {
				item.Status = StatusAbsent
			}
		}
		res.Items = append(res.Items, item)
	}
	return res
}

func purgeResultsByList(ctx context.Context, app *imagor.Imagor, req Request, maxItems int, res *ResultsResult) {
	stemDot := resultStemPrefix(req.Image)
	ctxWithSource := imagor.ContextWithSourceImageKey(ctx, req.Image)

	for _, st := range app.ResultStorages {
		lister, ok := st.(imagor.StorageLister)
		if !ok {
			continue
		}
		normPrefix, ok := lister.NormalizeKey(stemDot)
		if !ok {
			continue
		}
		remaining := maxItems
		if maxItems > 0 {
			remaining = maxItems - len(res.Items)
			if remaining <= 0 {
				res.Truncated = true
				break
			}
		}
		keys, truncated, err := lister.List(ctxWithSource, stemDot, remaining)
		if err != nil {
			if errors.Is(err, imagor.ErrInvalid) {
				continue
			}
			if app.Logger != nil {
				app.Logger.Warn("purge-list", zap.String("image", req.Image), zap.Error(err))
			}
			res.Error = err.Error()
			continue
		}
		if truncated {
			res.Truncated = true
		}

		var matched []string
		for _, k := range keys {
			if isMatchingResultKey(k, normPrefix) {
				matched = append(matched, k)
			}
		}
		if len(matched) == 0 {
			continue
		}

		if req.DryRun {
			for _, k := range matched {
				res.Items = append(res.Items, ResultItem{
					Key:    k,
					Name:   path.Base(k),
					Status: StatusFound,
				})
			}
			continue
		}

		if bd, ok := st.(imagor.StorageBatchDeleter); ok {
			absent, errs := bd.DeleteKeys(ctxWithSource, matched)
			for _, k := range matched {
				item := ResultItem{
					Key:  k,
					Name: path.Base(k),
				}
				if e, hasErr := errs[k]; hasErr {
					item.Status = StatusError
					item.Error = e.Error()
				} else if absent[k] {
					item.Status = StatusAbsent
				} else {
					item.Status = StatusRemoved
				}
				res.Items = append(res.Items, item)
			}
			continue
		}

		for _, k := range matched {
			item := ResultItem{
				Key:  k,
				Name: path.Base(k),
			}
			err := st.Delete(ctxWithSource, k)
			switch {
			case err == nil:
				item.Status = StatusRemoved
			case isNotFound(err):
				item.Status = StatusAbsent
			default:
				item.Status = StatusError
				item.Error = err.Error()
			}
			res.Items = append(res.Items, item)
		}
	}
}

func statAndDeleteKey(ctx context.Context, storages []imagor.Storage, key string, dryRun bool) (found bool, removed bool, errMsg string) {
	for _, st := range storages {
		_, err := st.Stat(ctx, key)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			errMsg = err.Error()
			continue
		}
		found = true
		if dryRun {
			continue
		}
		if err = st.Delete(ctx, key); err != nil {
			if isNotFound(err) {
				continue
			}
			errMsg = err.Error()
			continue
		}
		removed = true
	}
	return found, removed, errMsg
}

func isNotFound(err error) bool {
	return errors.Is(err, imagor.ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

func invalidateCaches(app *imagor.Imagor, image string) {
	trimmed := strings.TrimPrefix(image, "/")
	for _, proc := range app.Processors {
		if cd, ok := proc.(imagor.CacheDeleter); ok {
			cd.DeleteFromCache(image)
			if trimmed != image {
				cd.DeleteFromCache(trimmed)
			}
		}
	}
}

// resultStemPrefix mirrors SuffixResultStorageHasher / SizeSuffixResultStorageHasher:
// strips the extension from the basename (when present after the last slash) and
// appends a trailing dot.
func resultStemPrefix(image string) string {
	dotIdx := strings.LastIndex(image, ".")
	slashIdx := strings.LastIndex(image, "/")
	if dotIdx > -1 && slashIdx < dotIdx {
		return image[:dotIdx] + "."
	}
	return image + "."
}

func isMatchingResultKey(key, normPrefix string) bool {
	if !strings.HasPrefix(key, normPrefix) {
		return false
	}
	return resultSuffixRegex.MatchString(key[len(normPrefix):])
}

func isSuffixOrSizeHasher(h imagorpath.ResultStorageHasher) bool {
	if h == nil {
		return false
	}
	v := reflect.ValueOf(h)
	if v.Kind() != reflect.Func {
		return false
	}
	ptr := v.Pointer()
	return ptr == reflect.ValueOf(imagorpath.SuffixResultStorageHasher).Pointer() ||
		ptr == reflect.ValueOf(imagorpath.SizeSuffixResultStorageHasher).Pointer()
}
