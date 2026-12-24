package vipsprocessor

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/cshum/imagor"
	"github.com/cshum/imagor/imagorpath"
	"github.com/cshum/vipsgen/v2/vips818"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The values are written into a real APP13 Photoshop IRB / IPTC-NAA block of a
// JPEG file, so libvips itself parses them as IPTC. Nothing is attached to the
// image with SetBlob.
var testIptcValues = []string{
	"Synthetic Author Byline",
	"Synthetic Credit Line",
	"(c) 2026 Synthetic Rights",
}

// testIptcApp13 builds a JPEG APP13 payload with a Photoshop IRB resource
// 0x0404 carrying IPTC IIM datasets: By-line (2:80), Credit (2:110) and
// Copyright Notice (2:116).
func testIptcApp13() []byte {
	var iim []byte
	addDataset := func(dataset byte, value string) {
		iim = append(iim, 0x1c, 2, dataset, byte(len(value)>>8), byte(len(value)))
		iim = append(iim, value...)
	}
	addDataset(80, testIptcValues[0])
	addDataset(110, testIptcValues[1])
	addDataset(116, testIptcValues[2])

	var irb []byte
	irb = append(irb, "8BIM"...)
	irb = append(irb, 0x04, 0x04)
	// Empty Pascal string name: zero length plus one pad byte keeps it even.
	irb = append(irb, 0x00, 0x00)
	irb = binary.BigEndian.AppendUint32(irb, uint32(len(iim)))
	irb = append(irb, iim...)
	if len(iim)%2 == 1 {
		irb = append(irb, 0x00)
	}
	return append([]byte("Photoshop 3.0\x00"), irb...)
}

// testInjectApp13 inserts an APP13 marker segment right after SOI.
func testInjectApp13(jpeg, payload []byte) []byte {
	segLen := len(payload) + 2
	out := make([]byte, 0, len(jpeg)+segLen+2)
	out = append(out, jpeg[:2]...)
	out = append(out, 0xff, 0xed, byte(segLen>>8), byte(segLen))
	out = append(out, payload...)
	out = append(out, jpeg[2:]...)
	return out
}

type testJpegAppSegment struct {
	marker  byte
	payload []byte
}

func testJpegAppSegments(t *testing.T, data []byte) []testJpegAppSegment {
	t.Helper()
	require.GreaterOrEqual(t, len(data), 4, "JPEG is too short")
	require.Equal(t, []byte{0xff, 0xd8}, data[:2], "JPEG must start with SOI")
	var segments []testJpegAppSegment
	for i := 2; i < len(data); {
		require.Equal(t, byte(0xff), data[i], "expected JPEG marker at offset %d", i)
		for i < len(data) && data[i] == 0xff {
			i++
		}
		require.Less(t, i, len(data), "truncated JPEG marker")
		marker := data[i]
		i++
		if marker == 0xd9 || marker == 0xda {
			break
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd8) {
			continue
		}
		require.LessOrEqual(t, i+2, len(data), "truncated marker length")
		length := int(binary.BigEndian.Uint16(data[i : i+2]))
		require.GreaterOrEqual(t, length, 2)
		require.LessOrEqual(t, i+length, len(data), "truncated marker 0x%02x", marker)
		if marker >= 0xe0 && marker <= 0xef {
			segments = append(segments, testJpegAppSegment{
				marker:  marker,
				payload: data[i+2 : i+length],
			})
		}
		i += length
	}
	return segments
}

func testProcessImage(t *testing.T, src []byte, path string) []byte {
	t.Helper()
	v := NewProcessor()
	blob := imagor.NewBlobFromBytes(src)
	out, err := v.Process(context.Background(), blob, imagorpath.Parse("/unsafe/"+path), nil)
	require.NoError(t, err)
	data, err := out.ReadAll()
	require.NoError(t, err)
	return data
}

func testAssertNoIptcBytes(t *testing.T, out []byte) {
	t.Helper()
	for _, value := range testIptcValues {
		assert.NotContains(t, string(out), value)
	}
	assert.NotContains(t, string(out), "8BIM\x04\x04", "Photoshop IRB IPTC resource must not survive")
	assert.NotContains(t, string(out), "\x1c\x02\x50", "IPTC IIM By-line dataset must not survive")
}

func testAssertNoApp13Iptc(t *testing.T, out []byte) {
	t.Helper()
	for _, seg := range testJpegAppSegments(t, out) {
		if seg.marker == 0xed {
			assert.False(t, bytes.HasPrefix(seg.payload, []byte("Photoshop 3.0\x00")),
				"output JPEG still carries an APP13 Photoshop IRB / IPTC segment")
		}
	}
}

// TestStripExifRemovesRealIptcFromOutput covers the regular path in filter.go
// (img.RemoveExif) through the processor entry point. The control subtest proves
// the fixture carries IPTC into the output when strip_exif() is not requested.
func TestStripExifRemovesRealIptcFromOutput(t *testing.T) {
	src := testInjectApp13(readTestData(t, "demo1.jpg"), testIptcApp13())

	// The injected APP13 must be recognized by libvips as IPTC, not a test-made field.
	img, err := vips.NewImageFromBuffer(src, nil)
	require.NoError(t, err)
	require.True(t, img.HasField("iptc-data"), "the source JPEG must load a real iptc-data block")
	t.Logf("source JPEG metadata: iptc-data=%v ipct-data=%v",
		img.HasField("iptc-data"), img.HasField("ipct-data"))
	img.Close()

	t.Run("control without strip_exif keeps IPTC", func(t *testing.T) {
		out := testProcessImage(t, src, "fit-in/100x100/source.jpg")
		require.NotEmpty(t, out)
		assert.Contains(t, string(out), testIptcValues[0],
			"unstripped output must carry the IPTC By-line value")
		var hasIptc bool
		for _, seg := range testJpegAppSegments(t, out) {
			if seg.marker == 0xed && bytes.HasPrefix(seg.payload, []byte("Photoshop 3.0\x00")) {
				hasIptc = true
			}
		}
		assert.True(t, hasIptc, "unstripped output JPEG must carry the APP13 IPTC segment")
	})

	for _, format := range []string{"jpeg", "webp", "avif", "tiff"} {
		t.Run("strip_exif output "+format, func(t *testing.T) {
			path := "fit-in/100x100/filters:format(" + format + "):strip_exif()/source.jpg"
			out := testProcessImage(t, src, path)
			require.NotEmpty(t, out)
			testAssertNoIptcBytes(t, out)
			if format == "jpeg" {
				testAssertNoApp13Iptc(t, out)
			}
		})
	}
}

// TestStripExifKeepingGainmapRealIptc covers the gainmap path in gainmap.go
// through the processor entry point.
func TestStripExifKeepingGainmapRealIptc(t *testing.T) {
	if !vips.HasOperation("uhdrload") {
		t.Skip("libvips is built without libultrahdr")
	}
	src := testInjectApp13(readTestData(t, "ultra-hdr.jpg"), testIptcApp13())

	img, err := vips.NewImageFromBuffer(src, nil)
	require.NoError(t, err)
	require.Equal(t, vips.ImageTypeUhdr, img.Format(), "the fixture must take the UltraHDR loader path")
	t.Logf("source UHDR metadata: iptc-data=%v ipct-data=%v",
		img.HasField("iptc-data"), img.HasField("ipct-data"))
	img.Close()

	out := testProcessImage(t, src, "fit-in/100x100/filters:strip_exif()/source.jpg")
	require.NotEmpty(t, out)
	testAssertNoIptcBytes(t, out)
	testAssertNoApp13Iptc(t, out)

	// KeepAll makes libvips rebuild a minimal EXIF block on save even after
	// RemoveExif, so the surviving gain map is what shows the gainmap path ran:
	// the plain RemoveExif path would have dropped gainmap-data.
	img, err = vips.NewImageFromBuffer(out, nil)
	require.NoError(t, err)
	defer img.Close()
	gainmap, ok := img.Gainmap()
	if ok {
		gainmap.Close()
	}
	assert.True(t, ok, "strip_exif must keep the gain map through the gainmap path")
}
