package vipsprocessor

import (
	"context"
	"io"
	"runtime"

	"github.com/cshum/imagor"
	"github.com/cshum/vipsgen/v2/vips818"
)

// FallbackFunc vips.Image fallback handler when vips.NewImageFromSource failed
type FallbackFunc func(blob *imagor.Blob, options *vips.LoadOptions) (*vips.Image, error)

// bufferFallbackFunc load image from buffer FallbackFunc
func bufferFallbackFunc(blob *imagor.Blob, options *vips.LoadOptions, limit int64) (*vips.Image, error) {
	buf, err := blob.ReadAllLimit(limit)
	if err != nil {
		return nil, err
	}
	return vips.NewImageFromBuffer(buf, options)
}

func estimateMaxBMPFileSize(maxResolution int64) int64 {
	const (
		bmpHeaderSize = 54
		bytesPerPixel = 4   // 32-bit RGBA (worst case)
		safetyMargin  = 1.2 // 20% buffer
	)
	return int64(float64(bmpHeaderSize+maxResolution*bytesPerPixel) * safetyMargin)
}

func (v *Processor) loadImageFromBMP(r io.Reader) (*vips.Image, error) {
	return v.loadImageFromBMPContext(context.Background(), r)
}

func (v *Processor) loadImageFromBMPContext(ctx context.Context, r io.Reader) (*vips.Image, error) {
	pix, err := decodeBMP(r, bmpLimits{
		unlimited:     v.Unlimited,
		maxWidth:      v.MaxWidth,
		maxHeight:     v.MaxHeight,
		maxResolution: v.MaxResolution,
	})
	if err != nil {
		return nil, err
	}
	var img *vips.Image
	if hasContextResource(ctx) {
		img, err = vips.NewImageFromMemory(pix.data, pix.width, pix.height, pix.bands)
		if err != nil {
			return nil, err
		}
		// libvips reads the buffer lazily and the Copy below drops it.
		contextDefer(ctx, func() { runtime.KeepAlive(pix.data) })
	} else {
		img, err = vips.NewImageFromMemoryCopy(pix.data, pix.width, pix.height, pix.bands)
		if err != nil {
			return nil, err
		}
	}
	// Raw images are tagged multiband; BMP pixels are sRGB.
	if copied, copyErr := img.Copy(&vips.CopyOptions{
		Interpretation: vips.InterpretationSrgb,
	}); copyErr == nil {
		img.Close()
		return copied, nil
	}
	return img, nil
}

type readErrorTracker struct {
	r   io.Reader
	err error
}

func (t *readErrorTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF && t.err == nil {
		t.err = err
	}
	return n, err
}

func (t *readErrorTracker) Err() error { return t.err }

func (v *Processor) loadImageFromBMPBlob(ctx context.Context, blob *imagor.Blob) (*vips.Image, error) {
	if !v.Unlimited && blob.Size() > estimateMaxBMPFileSize(int64(v.MaxResolution)) {
		return nil, imagor.ErrMaxResolutionExceeded
	}
	r, err := v.newSourceReaderFromBlob(blob)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = r.Close()
	}()
	var reader io.Reader = r
	if reporter, ok := r.(sourceErrorReporter); ok {
		trackSourceRead(ctx, reporter)
	} else {
		tracker := &readErrorTracker{r: r}
		trackSourceRead(ctx, tracker)
		reader = tracker
	}
	return v.loadImageFromBMPContext(ctx, reader)
}

// fallbackBufferLimit is the memory a decode at MaxResolution would cost;
// negative means no limit.
func (v *Processor) fallbackBufferLimit() int64 {
	if v.Unlimited || v.MaxResolution <= 0 {
		return -1
	}
	return int64(v.MaxResolution) * 4
}

func (v *Processor) bmpFallbackFunc(blob *imagor.Blob, _ *vips.LoadOptions) (*vips.Image, error) {
	if blob.BlobType() != imagor.BlobTypeBMP {
		return nil, imagor.ErrUnsupportedFormat
	}
	return v.loadImageFromBMPBlob(context.Background(), blob)
}
