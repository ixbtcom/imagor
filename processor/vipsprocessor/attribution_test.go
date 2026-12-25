package vipsprocessor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cshum/imagor"
	"github.com/cshum/imagor/imagorpath"
	vips "github.com/cshum/vipsgen/v2/vips818"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The attribution fixtures are synthetic images generated for these tests. They
// carry allowed credit fields together with fields that must never reach the
// output: GPS, serial numbers, EXIF thumbnails, MakerNote and extra XMP/IPTC
// properties.

const (
	xmpNS       = "http://purl.org/dc/elements/1.1/"
	rdfNS       = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	psNS        = "http://ns.adobe.com/photoshop/1.0/"
	xmlNS       = "http://www.w3.org/XML/1998/namespace"
	exifNS      = "http://ns.adobe.com/exif/1.0/"
	plusNS      = "http://ns.useplus.org/ldf/xmp/1.0/"
	xmpRightsNS = "http://ns.adobe.com/xap/1.0/rights/"
	iptcExtNS   = "http://iptc.org/std/Iptc4xmpExt/2008-02-29/"
)

type testLicensor struct {
	name string
	url  string
}

type wantAttribution struct {
	authors           []string
	credit            string
	copyright         string
	licensors         []testLicensor
	webStatement      string
	digitalSourceType string
}

var (
	wantFull = wantAttribution{
		authors:   []string{"Synthetic Author", "Second Author"},
		credit:    "Synthetic Credit",
		copyright: "(c) 2026 Synthetic Press",
		licensors: []testLicensor{{
			name: "Synthetic Licensor",
			url:  "https://license.example/terms",
		}},
		webStatement:      "https://rights.example/statement",
		digitalSourceType: "http://cv.iptc.org/newscodes/digitalsourcetype/trainedAlgorithmicMedia",
	}
	wantCyrillic = wantAttribution{
		authors:   []string{"Иван Автор", "Мария & <Соавтор>"},
		credit:    "Отдел «Медиа» & <тест>",
		copyright: "© 2026 Издание & Ко <права>",
		licensors: []testLicensor{{
			name: "ООО «Права» & <Ко>",
			url:  "https://license.example/terms?a=1&b=2",
		}},
		webStatement:      "https://rights.example/statement?x=1&y=2",
		digitalSourceType: "http://cv.iptc.org/newscodes/digitalsourcetype/humanEdits",
	}
	wantAttribute = wantAttribution{
		authors:   []string{"Attribute Author", "Synthetic Author", "Second Author"},
		credit:    "Attribute Credit",
		copyright: "Attribute Rights",
		licensors: []testLicensor{{
			name: "Attribute Licensor",
			url:  "https://license.example/attribute",
		}},
		webStatement:      "https://rights.example/attribute",
		digitalSourceType: "http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture",
	}
)

func attributionFixturePath(name string) string {
	return filepath.Join(testDataDir, "attribution", name)
}

func renderAttributionFixture(t *testing.T, opts []Option, fixture, path string) []byte {
	t.Helper()
	v := NewProcessor(opts...)
	params := imagorpath.Parse("/unsafe/" + path)
	blob := imagor.NewBlobFromFile(attributionFixturePath(fixture))
	out, err := v.Process(context.Background(), blob, params, nil)
	require.NoError(t, err)
	data, err := out.ReadAll()
	require.NoError(t, err)
	return data
}

func keepAttributionOptions() []Option {
	return []Option{WithStripMetadata(true), WithKeepAttribution(true)}
}

func testPath(format, fixture string) string {
	if format == "" {
		return "fit-in/100x100/" + fixture
	}
	return "fit-in/100x100/filters:format(" + format + ")/" + fixture
}

// --- independent test-side metadata parsers --------------------------------

type testJPEGMeta struct {
	exifPayload  []byte
	xmpPayload   []byte
	iptcPayloads [][]byte
	exifCount    int
	xmpCount     int
	iptcCount    int
	hasICC       bool
}

func collectTestJPEG(t *testing.T, data []byte) testJPEGMeta {
	t.Helper()
	require.GreaterOrEqual(t, len(data), 4, "JPEG is too short")
	require.Equal(t, []byte{0xFF, 0xD8}, data[:2], "JPEG must start with SOI")
	var out testJPEGMeta
	i := 2
	for i < len(data) {
		require.Equal(t, byte(0xFF), data[i], "expected JPEG marker at offset %d", i)
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		require.Less(t, i, len(data), "truncated JPEG marker")
		marker := data[i]
		i++
		if marker == 0xD9 || marker == 0xDA {
			break
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD8) {
			continue
		}
		require.LessOrEqual(t, i+2, len(data), "truncated JPEG segment header")
		length := int(binary.BigEndian.Uint16(data[i : i+2]))
		require.GreaterOrEqual(t, length, 2)
		require.LessOrEqual(t, i+length, len(data), "truncated JPEG segment")
		payload := data[i+2 : i+length]
		i += length
		switch marker {
		case 0xE1:
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				out.exifCount++
				if out.exifPayload == nil {
					out.exifPayload = bytes.TrimPrefix(payload, []byte("Exif\x00\x00"))
				}
			} else if bytes.HasPrefix(payload, []byte("http://ns.adobe.com/xap/1.0/\x00")) {
				out.xmpCount++
				if out.xmpPayload == nil {
					out.xmpPayload = bytes.TrimPrefix(payload, []byte("http://ns.adobe.com/xap/1.0/\x00"))
				}
			}
		case 0xE2:
			if bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00")) {
				out.hasICC = true
			}
		case 0xED:
			if bytes.HasPrefix(payload, []byte("Photoshop 3.0\x00")) {
				out.iptcCount++
				out.iptcPayloads = append(out.iptcPayloads, payload)
			}
		}
	}
	return out
}

type testWebPMeta struct {
	exifPayload []byte
	xmpPayload  []byte
	hasICC      bool
	chunks      []string
}

func collectTestWebP(t *testing.T, data []byte) testWebPMeta {
	t.Helper()
	require.GreaterOrEqual(t, len(data), 12, "WebP is too short")
	require.Equal(t, "RIFF", string(data[:4]))
	require.Equal(t, "WEBP", string(data[8:12]))
	var out testWebPMeta
	i := 12
	for i+8 <= len(data) {
		fourcc := string(data[i : i+4])
		size := int(binary.LittleEndian.Uint32(data[i+4 : i+8]))
		i += 8
		require.LessOrEqual(t, i+size, len(data), "truncated WebP chunk %s", fourcc)
		payload := data[i : i+size]
		i += size
		if size%2 == 1 {
			i++
		}
		out.chunks = append(out.chunks, fourcc)
		switch fourcc {
		case "EXIF":
			out.exifPayload = payload
		case "XMP ":
			out.xmpPayload = payload
		case "ICCP":
			out.hasICC = true
		}
	}
	return out
}

type testExifEntry struct {
	typ   uint16
	count uint32
	raw   []byte
}

type testExifInfo struct {
	ifd0        map[uint16]testExifEntry
	exifIFD     map[uint16]testExifEntry
	orientation int
	artist      string
	copyright   string
	hasGPS      bool
	hasThumb    bool
	forbidden   []string
}

var allowedIFD0Tags = map[uint16]bool{
	0x0112: true, // Orientation (allowed only as 1, checked separately)
	0x011A: true, // XResolution
	0x011B: true, // YResolution
	0x0128: true, // ResolutionUnit
	0x013B: true, // Artist
	0x0213: true, // YCbCrPositioning
	0x8298: true, // Copyright
	0x8769: true, // Exif IFD pointer
	0x8825: true, // GPS IFD pointer
}

var allowedExifIFDTags = map[uint16]bool{
	0x9000: true, // ExifVersion
	0x9101: true, // ComponentsConfiguration
	0xA000: true, // FlashpixVersion
	0xA001: true, // ColorSpace
	0xA002: true, // PixelXDimension
	0xA003: true, // PixelYDimension
}

func testTypeSize(typ uint16) (int, bool) {
	switch typ {
	case 1, 2, 6, 7:
		return 1, true
	case 3, 8:
		return 2, true
	case 4, 9:
		return 4, true
	case 5, 10:
		return 8, true
	}
	return 0, false
}

func parseTestTIFF(t *testing.T, raw []byte) testExifInfo {
	t.Helper()
	data := bytes.TrimPrefix(raw, []byte("Exif\x00\x00"))
	require.GreaterOrEqual(t, len(data), 8, "EXIF block is too short")
	var bo binary.ByteOrder
	switch string(data[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		t.Fatalf("unknown EXIF byte order %q", data[:2])
	}
	require.Equal(t, uint16(42), bo.Uint16(data[2:4]), "EXIF TIFF magic")
	ifd0Offset := int(bo.Uint32(data[4:8]))
	require.GreaterOrEqual(t, ifd0Offset, 8)
	require.LessOrEqual(t, ifd0Offset+2, len(data))

	readIFD := func(offset int) (map[uint16]testExifEntry, int) {
		require.GreaterOrEqual(t, offset, 8)
		require.LessOrEqual(t, offset+2, len(data), "IFD offset out of range")
		n := int(bo.Uint16(data[offset : offset+2]))
		require.LessOrEqual(t, offset+2+n*12+4, len(data), "IFD entries out of range")
		entries := make(map[uint16]testExifEntry, n)
		for i := range n {
			p := offset + 2 + i*12
			tag := bo.Uint16(data[p : p+2])
			typ := bo.Uint16(data[p+2 : p+4])
			count := bo.Uint32(data[p+4 : p+8])
			size, ok := testTypeSize(typ)
			require.True(t, ok, "unknown TIFF type %d", typ)
			total := int(count) * size
			require.GreaterOrEqual(t, total, 0)
			var rawVal []byte
			if total <= 4 {
				rawVal = append([]byte(nil), data[p+8:p+8+total]...)
			} else {
				off := int(bo.Uint32(data[p+8 : p+12]))
				require.GreaterOrEqual(t, off, 0)
				require.LessOrEqual(t, off+total, len(data), "TIFF value out of range")
				rawVal = append([]byte(nil), data[off:off+total]...)
			}
			entries[tag] = testExifEntry{typ: typ, count: count, raw: rawVal}
		}
		next := int(bo.Uint32(data[offset+2+n*12 : offset+2+n*12+4]))
		return entries, next
	}
	ascii := func(e testExifEntry) string {
		if e.typ != 2 {
			return ""
		}
		return string(bytes.TrimRight(e.raw, "\x00"))
	}
	info := testExifInfo{ifd0: map[uint16]testExifEntry{}, exifIFD: map[uint16]testExifEntry{}}
	var next int
	info.ifd0, next = readIFD(ifd0Offset)
	for tag, e := range info.ifd0 {
		if !allowedIFD0Tags[tag] {
			info.forbidden = append(info.forbidden, fmt.Sprintf("IFD0 tag 0x%04X", tag))
		}
		switch tag {
		case 0x0112:
			require.Equal(t, uint16(3), e.typ)
			require.GreaterOrEqual(t, len(e.raw), 2)
			info.orientation = int(bo.Uint16(e.raw[:2]))
		case 0x013B:
			info.artist = ascii(e)
		case 0x8298:
			info.copyright = ascii(e)
		case 0x8769:
			off := int(bo.Uint32(e.raw[:4]))
			info.exifIFD, _ = readIFD(off)
		case 0x8825:
			info.hasGPS = true
		}
	}
	if next != 0 {
		info.hasThumb = true
	}
	for tag := range info.exifIFD {
		if !allowedExifIFDTags[tag] {
			info.forbidden = append(info.forbidden, fmt.Sprintf("ExifIFD tag 0x%04X", tag))
		}
	}
	return info
}

type testXMLNode struct {
	Name     xml.Name
	Attrs    []xml.Attr
	Text     string
	Children []*testXMLNode
}

func parseTestXML(t *testing.T, data []byte) *testXMLNode {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	var root *testXMLNode
	var stack []*testXMLNode
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "XMP must be well-formed XML")
		switch v := tok.(type) {
		case xml.StartElement:
			n := &testXMLNode{Name: v.Name, Attrs: append([]xml.Attr(nil), v.Attr...)}
			if len(stack) == 0 {
				require.Nil(t, root, "XMP must have a single root element")
				root = n
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			require.NotEmpty(t, stack, "unbalanced XMP XML")
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].Text += string(v)
			}
		}
	}
	require.NotNil(t, root, "XMP root element missing")
	require.Empty(t, stack, "unclosed XMP XML element")
	return root
}

type testXMPInfo struct {
	creators          []string
	rights            string
	credit            string
	licensors         []testLicensor
	webStatement      string
	digitalSourceType string
	forbidden         []string
}

func extractTestLicensors(root *testXMLNode) []testLicensor {
	var out []testLicensor
	var collectItem func(n *testXMLNode, item *testLicensor)
	collectItem = func(n *testXMLNode, item *testLicensor) {
		for _, a := range n.Attrs {
			if a.Name.Space == plusNS && a.Name.Local == "LicensorName" {
				if v := strings.TrimSpace(a.Value); v != "" {
					item.name = v
				}
			}
			if a.Name.Space == plusNS && a.Name.Local == "LicensorURL" {
				if v := strings.TrimSpace(a.Value); v != "" {
					item.url = v
				}
			}
		}
		if n.Name.Space == plusNS && n.Name.Local == "LicensorName" {
			if v := strings.TrimSpace(n.Text); v != "" {
				item.name = v
			}
		}
		if n.Name.Space == plusNS && n.Name.Local == "LicensorURL" {
			if v := strings.TrimSpace(n.Text); v != "" {
				item.url = v
			}
		}
		for _, child := range n.Children {
			collectItem(child, item)
		}
	}
	var find func(n *testXMLNode)
	find = func(n *testXMLNode) {
		if n.Name.Space == plusNS && n.Name.Local == "Licensor" {
			var items []*testXMLNode
			var collectLi func(child *testXMLNode)
			collectLi = func(child *testXMLNode) {
				if child.Name.Space == rdfNS && child.Name.Local == "li" {
					items = append(items, child)
					return
				}
				for _, sub := range child.Children {
					collectLi(sub)
				}
			}
			collectLi(n)
			if len(items) == 0 {
				items = []*testXMLNode{n}
			}
			for _, item := range items {
				var l testLicensor
				collectItem(item, &l)
				if l.name != "" || l.url != "" {
					out = append(out, l)
				}
			}
			return
		}
		for _, child := range n.Children {
			find(child)
		}
	}
	find(root)
	return out
}

func parseTestXMP(t *testing.T, data []byte) testXMPInfo {
	t.Helper()
	root := parseTestXML(t, data)
	var info testXMPInfo
	var walk func(n *testXMLNode, inDescription bool)
	walk = func(n *testXMLNode, inDescription bool) {
		switch n.Name.Space {
		case "adobe:ns:meta/":
			if n.Name.Local != "xmpmeta" {
				info.forbidden = append(info.forbidden, "element "+n.Name.Local)
			}
		case rdfNS:
			switch n.Name.Local {
			case "RDF", "Description", "Seq", "Alt", "Bag", "li":
			default:
				info.forbidden = append(info.forbidden, "element rdf:"+n.Name.Local)
			}
		case xmpNS:
			if n.Name.Local != "creator" && n.Name.Local != "rights" {
				info.forbidden = append(info.forbidden, "element dc:"+n.Name.Local)
			}
		case psNS:
			if n.Name.Local != "Credit" {
				info.forbidden = append(info.forbidden, "element photoshop:"+n.Name.Local)
			}
		case plusNS:
			switch n.Name.Local {
			case "Licensor", "LicensorName", "LicensorURL":
			default:
				info.forbidden = append(info.forbidden, "element plus:"+n.Name.Local)
			}
		case xmpRightsNS:
			if n.Name.Local != "WebStatement" {
				info.forbidden = append(info.forbidden, "element xmpRights:"+n.Name.Local)
			}
		case iptcExtNS:
			if n.Name.Local != "DigitalSourceType" {
				info.forbidden = append(info.forbidden, "element Iptc4xmpExt:"+n.Name.Local)
			}
		default:
			info.forbidden = append(info.forbidden, "element "+n.Name.Space+":"+n.Name.Local)
		}
		isDescription := n.Name.Space == rdfNS && n.Name.Local == "Description"
		for _, a := range n.Attrs {
			if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" || a.Name.Space == "http://www.w3.org/2000/xmlns/" {
				continue
			}
			if isDescription && a.Name.Space == rdfNS && a.Name.Local == "about" {
				continue
			}
			if n.Name.Space == rdfNS && n.Name.Local == "li" && a.Name.Space == rdfNS && a.Name.Local == "parseType" {
				continue
			}
			if n.Name.Space == rdfNS && n.Name.Local == "li" && a.Name.Local == "lang" &&
				(a.Name.Space == "xml" || a.Name.Space == xmlNS) {
				continue
			}
			if a.Name.Space == plusNS && (a.Name.Local == "LicensorName" || a.Name.Local == "LicensorURL") {
				continue
			}
			if isDescription && a.Name.Space == xmpRightsNS && a.Name.Local == "WebStatement" {
				info.webStatement = strings.TrimSpace(a.Value)
				continue
			}
			if isDescription && a.Name.Space == iptcExtNS && a.Name.Local == "DigitalSourceType" {
				info.digitalSourceType = strings.TrimSpace(a.Value)
				continue
			}
			if isDescription && a.Name.Space == xmpNS && a.Name.Local == "creator" {
				info.creators = append(info.creators, strings.TrimSpace(a.Value))
				continue
			}
			if isDescription && a.Name.Space == xmpNS && a.Name.Local == "rights" {
				info.rights = strings.TrimSpace(a.Value)
				continue
			}
			if isDescription && a.Name.Space == psNS && a.Name.Local == "Credit" {
				info.credit = strings.TrimSpace(a.Value)
				continue
			}
			if a.Name.Space == exifNS {
				info.forbidden = append(info.forbidden, "attribute exif:"+a.Name.Local)
				continue
			}
			info.forbidden = append(info.forbidden, fmt.Sprintf("attribute %s:%s on %s", a.Name.Space, a.Name.Local, n.Name.Local))
		}
		switch {
		case n.Name.Space == xmpNS && n.Name.Local == "creator":
			var lis []string
			var collectLi func(child *testXMLNode)
			collectLi = func(child *testXMLNode) {
				if child.Name.Space == rdfNS && child.Name.Local == "li" {
					lis = append(lis, strings.TrimSpace(child.Text))
					for _, sub := range child.Children {
						collectLi(sub)
					}
					return
				}
				for _, sub := range child.Children {
					collectLi(sub)
				}
			}
			for _, child := range n.Children {
				collectLi(child)
			}
			if len(lis) > 0 {
				info.creators = append(info.creators, lis...)
			} else if v := strings.TrimSpace(n.Text); v != "" {
				info.creators = append(info.creators, v)
			}
		case n.Name.Space == xmpNS && n.Name.Local == "rights":
			var alt []struct {
				lang string
				text string
			}
			var collect func(child *testXMLNode)
			collect = func(child *testXMLNode) {
				if child.Name.Space == rdfNS && child.Name.Local == "li" {
					lang := ""
					for _, a := range child.Attrs {
						if a.Name.Local == "lang" {
							lang = a.Value
						}
					}
					alt = append(alt, struct {
						lang string
						text string
					}{lang, strings.TrimSpace(child.Text)})
					return
				}
				for _, sub := range child.Children {
					collect(sub)
				}
			}
			for _, child := range n.Children {
				collect(child)
			}
			if len(alt) > 0 {
				info.rights = alt[0].text
				for _, item := range alt {
					if strings.EqualFold(item.lang, "x-default") {
						info.rights = item.text
						break
					}
				}
			} else if v := strings.TrimSpace(n.Text); v != "" {
				info.rights = v
			}
		case n.Name.Space == psNS && n.Name.Local == "Credit":
			info.credit = strings.TrimSpace(n.Text)
		case n.Name.Space == xmpRightsNS && n.Name.Local == "WebStatement":
			info.webStatement = strings.TrimSpace(n.Text)
		case n.Name.Space == iptcExtNS && n.Name.Local == "DigitalSourceType":
			info.digitalSourceType = strings.TrimSpace(n.Text)
		}
		for _, child := range n.Children {
			walk(child, isDescription)
		}
	}
	walk(root, false)
	info.licensors = extractTestLicensors(root)
	return info
}

type testIPTCInfo struct {
	byLines   []string
	credit    string
	copyright string
	forbidden []string
}

func parseTestIPTC(t *testing.T, payload []byte) testIPTCInfo {
	t.Helper()
	require.True(t, bytes.HasPrefix(payload, []byte("Photoshop 3.0\x00")), "APP13 must start with Photoshop IRB")
	p := payload[len("Photoshop 3.0\x00"):]
	var iim []byte
	for len(p) > 0 {
		require.GreaterOrEqual(t, len(p), 12, "truncated IRB header")
		require.Equal(t, "8BIM", string(p[:4]), "IRB signature")
		id := binary.BigEndian.Uint16(p[4:6])
		p = p[6:]
		nameLen := int(p[0])
		nameBytes := nameLen
		if (1+nameLen)%2 == 1 {
			nameBytes++
		}
		require.GreaterOrEqual(t, len(p), 1+nameBytes+4, "truncated IRB name")
		p = p[1+nameBytes:]
		size := int(binary.BigEndian.Uint32(p[:4]))
		p = p[4:]
		require.GreaterOrEqual(t, len(p), size, "truncated IRB data")
		block := p[:size]
		p = p[size:]
		if size%2 == 1 {
			p = p[1:]
		}
		if id == 0x0404 {
			iim = block
		}
	}
	require.NotEmpty(t, iim, "APP13 carries no IPTC-NAA resource")
	var info testIPTCInfo
	i := 0
	for i < len(iim) {
		require.LessOrEqual(t, i+5, len(iim), "truncated IPTC dataset")
		require.Equal(t, byte(0x1C), iim[i], "IPTC dataset marker")
		rec, ds := iim[i+1], iim[i+2]
		i += 3
		var size int
		if iim[i]&0x80 != 0 {
			nLen := int(iim[i] & 0x7F)
			require.GreaterOrEqual(t, nLen, 1)
			require.LessOrEqual(t, nLen, 4)
			i++
			require.LessOrEqual(t, i+nLen, len(iim), "truncated extended IPTC length")
			for j := range nLen {
				size = size<<8 | int(iim[i+j])
			}
			i += nLen
		} else {
			size = int(binary.BigEndian.Uint16(iim[i : i+2]))
			i += 2
		}
		require.GreaterOrEqual(t, size, 0)
		require.LessOrEqual(t, i+size, len(iim), "truncated IPTC value")
		val := string(iim[i : i+size])
		i += size
		switch [2]byte{rec, ds} {
		case [2]byte{1, 90}:
			if val != "\x1b%G" {
				info.forbidden = append(info.forbidden, fmt.Sprintf("unexpected charset %q", val))
			}
		case [2]byte{2, 80}:
			info.byLines = append(info.byLines, val)
		case [2]byte{2, 110}:
			info.credit = val
		case [2]byte{2, 116}:
			info.copyright = val
		default:
			info.forbidden = append(info.forbidden, fmt.Sprintf("IPTC %d:%d", rec, ds))
		}
	}
	return info
}

func assertNoForbiddenBytes(t *testing.T, data []byte) {
	t.Helper()
	for _, marker := range []string{
		"SENSITIVE",
		"SYNTHETIC-MAKERNOTE-PRIVATE",
		"SERIAL-123456",
		"Sensitive Tool",
		"Sensitive Keyword",
		"Sensitive City",
		"Sensitive Object",
		"Sensitive Caption",
		"Sensitive Address",
		"Sensitive Person",
	} {
		assert.False(t, bytes.Contains(data, []byte(marker)), "output leaked %q", marker)
	}
}

func verifyAttributionOutput(t *testing.T, format string, data []byte, want wantAttribution) {
	t.Helper()
	assertNoForbiddenBytes(t, data)
	checkExif := func(raw []byte) {
		info := parseTestTIFF(t, raw)
		assert.Empty(t, info.forbidden)
		assert.True(t, info.orientation == 0 || info.orientation == 1,
			"output orientation must not rotate again, got %d", info.orientation)
		assert.False(t, info.hasGPS, "GPS IFD must be absent")
		assert.False(t, info.hasThumb, "EXIF thumbnail must be absent")
		assert.True(t, utf8.ValidString(info.artist))
		assert.True(t, utf8.ValidString(info.copyright))
		assert.LessOrEqual(t, len(info.artist), maxAttributionFieldBytes)
		assert.LessOrEqual(t, len(info.copyright), maxAttributionFieldBytes)
		assert.Equal(t, strings.Join(want.authors, "; "), info.artist)
		assert.Equal(t, want.copyright, info.copyright)
	}
	checkXMP := func(raw []byte) {
		info := parseTestXMP(t, raw)
		assert.Empty(t, info.forbidden)
		assert.Equal(t, want.authors, info.creators)
		assert.Equal(t, want.rightsOrEmpty(), info.rights)
		assert.Equal(t, want.credit, info.credit)
		assert.Equal(t, want.licensors, info.licensors)
		assert.Equal(t, want.webStatement, info.webStatement)
		assert.Equal(t, want.digitalSourceType, info.digitalSourceType)
		for _, v := range append(append([]string{}, info.creators...), info.rights, info.credit, info.webStatement, info.digitalSourceType) {
			assert.True(t, utf8.ValidString(v))
			assert.LessOrEqual(t, len(v), maxAttributionFieldBytes)
		}
		for _, licensor := range info.licensors {
			assert.True(t, utf8.ValidString(licensor.name))
			assert.True(t, utf8.ValidString(licensor.url))
			assert.LessOrEqual(t, len(licensor.name), maxAttributionFieldBytes)
			assert.LessOrEqual(t, len(licensor.url), maxAttributionFieldBytes)
		}
	}
	switch format {
	case "jpeg":
		meta := collectTestJPEG(t, data)
		assert.False(t, meta.hasICC, "ICC profile must be stripped")
		require.Equal(t, 1, meta.exifCount, "one EXIF segment expected")
		require.Equal(t, 1, meta.xmpCount, "one XMP segment expected")
		require.Equal(t, 1, meta.iptcCount, "one IPTC segment expected")
		checkExif(meta.exifPayload)
		checkXMP(meta.xmpPayload)
		iptc := parseTestIPTC(t, meta.iptcPayloads[0])
		assert.Empty(t, iptc.forbidden)
		assert.Equal(t, want.authors, iptc.byLines)
		assert.Equal(t, want.credit, iptc.credit)
		assert.Equal(t, want.copyright, iptc.copyright)
		for _, v := range append(append([]string{}, iptc.byLines...), iptc.credit, iptc.copyright) {
			assert.True(t, utf8.ValidString(v))
			assert.LessOrEqual(t, len(v), maxAttributionFieldBytes)
		}
	case "webp":
		meta := collectTestWebP(t, data)
		assert.False(t, meta.hasICC, "ICC profile must be stripped")
		require.NotNil(t, meta.exifPayload, "WebP EXIF chunk missing")
		require.NotNil(t, meta.xmpPayload, "WebP XMP chunk missing")
		checkExif(meta.exifPayload)
		checkXMP(meta.xmpPayload)
		img, err := vips.NewImageFromBuffer(data, nil)
		require.NoError(t, err)
		defer img.Close()
		assert.Equal(t, vips.ImageTypeWebp, img.Format())
	case "avif":
		img, err := vips.NewImageFromBuffer(data, nil)
		require.NoError(t, err)
		defer img.Close()
		// libvips reports a buffer loaded from AVIF as heif; the format filter
		// still asked for AVIF and the container is AVIF.
		assert.True(t, img.Format() == vips.ImageTypeAvif || img.Format() == vips.ImageTypeHeif,
			"unexpected AVIF container format %v", img.Format())
		assert.False(t, img.HasICCProfile(), "ICC profile must be stripped")
		require.True(t, img.HasField("exif-data"), "AVIF EXIF missing")
		require.True(t, img.HasField("xmp-data"), "AVIF XMP missing")
		exif, err := img.GetBlob("exif-data")
		require.NoError(t, err)
		xmp, err := img.GetBlob("xmp-data")
		require.NoError(t, err)
		checkExif(exif)
		checkXMP(xmp)
		assert.True(t, img.Orientation() == 0 || img.Orientation() == 1,
			"AVIF orientation must not rotate again, got %d", img.Orientation())
	default:
		t.Fatalf("unknown output format %q", format)
	}
}

func (w wantAttribution) rightsOrEmpty() string {
	return w.copyright
}

func assertSamePixels(t *testing.T, a, b []byte) {
	t.Helper()
	ia, err := vips.NewImageFromBuffer(a, nil)
	require.NoError(t, err)
	defer ia.Close()
	ib, err := vips.NewImageFromBuffer(b, nil)
	require.NoError(t, err)
	defer ib.Close()
	assert.Equal(t, ib.Format(), ia.Format())
	require.Equal(t, ia.Width(), ib.Width())
	require.Equal(t, ia.PageHeight(), ib.PageHeight())
	require.Equal(t, ia.Bands(), ib.Bands())
	require.NoError(t, ia.Subtract(ib))
	require.NoError(t, ia.Abs())
	maxDiff, err := ia.Max(nil)
	require.NoError(t, err)
	assert.Equal(t, 0.0, maxDiff, "pixels differ")
}

// --- tests -----------------------------------------------------------------

func TestKeepAttributionFixtures(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		format  string
		want    wantAttribution
	}{
		{"jpeg from jpeg", "full.jpg", "jpeg", wantFull},
		{"webp from jpeg", "full.jpg", "webp", wantFull},
		{"avif from jpeg", "full.jpg", "avif", wantFull},
		{"webp from webp", "full.webp", "", wantFull},
		{"avif from avif", "full.avif", "", wantFull},
		{"cyrillic jpeg from jpeg", "cyrillic.jpg", "jpeg", wantCyrillic},
		{"cyrillic webp from jpeg", "cyrillic.jpg", "webp", wantCyrillic},
		{"cyrillic avif from jpeg", "cyrillic.jpg", "avif", wantCyrillic},
		{"cyrillic webp from webp", "cyrillic.webp", "", wantCyrillic},
		{"cyrillic avif from avif", "cyrillic.avif", "", wantCyrillic},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			format := tt.format
			if format == "" {
				format = map[string]string{"full.webp": "webp", "full.avif": "avif", "cyrillic.webp": "webp", "cyrillic.avif": "avif"}[tt.fixture]
			}
			out := renderAttributionFixture(t, keepAttributionOptions(), tt.fixture, testPath(tt.format, tt.fixture))
			verifyAttributionOutput(t, format, out, tt.want)
		})
	}
}

func TestKeepAttributionNoMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
		format  string
	}{
		{"jpeg from jpeg", "no-metadata.jpg", "jpeg"},
		{"webp from jpeg", "no-metadata.jpg", "webp"},
		{"avif from jpeg", "no-metadata.jpg", "avif"},
		{"webp source", "no-metadata.webp", ""},
		{"avif source", "no-metadata.avif", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := renderAttributionFixture(t, keepAttributionOptions(), tc.fixture, testPath(tc.format, tc.fixture))
			assertNoForbiddenBytes(t, out)
			switch tc.format {
			case "jpeg":
				meta := collectTestJPEG(t, out)
				assert.Equal(t, 0, meta.exifCount, "no EXIF expected")
				assert.Equal(t, 0, meta.xmpCount, "no XMP expected")
				assert.Equal(t, 0, meta.iptcCount, "no IPTC expected")
				assert.False(t, meta.hasICC)
			case "webp":
				meta := collectTestWebP(t, out)
				assert.Nil(t, meta.exifPayload)
				assert.Nil(t, meta.xmpPayload)
				assert.False(t, meta.hasICC)
			case "avif":
				img, err := vips.NewImageFromBuffer(out, nil)
				require.NoError(t, err)
				defer img.Close()
				assert.False(t, img.HasField("exif-data"))
				assert.False(t, img.HasField("xmp-data"))
				assert.False(t, img.HasICCProfile())
			case "":
				img, err := vips.NewImageFromBuffer(out, nil)
				require.NoError(t, err)
				defer img.Close()
				assert.False(t, img.HasField("exif-data"))
				assert.False(t, img.HasField("xmp-data"))
				assert.False(t, img.HasICCProfile())
			}
		})
	}
}

func TestKeepAttributionPreservesRotationAndColor(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		format  string
		path    string
		width   int
		height  int
	}{
		{"jpeg orientation", "full.jpg", "jpeg", "fit-in/48x48/full.jpg", 36, 48},
		{"webp orientation", "full.jpg", "webp", "fit-in/48x48/filters:format(webp)/full.jpg", 36, 48},
		{"avif orientation", "full.jpg", "avif", "fit-in/48x48/filters:format(avif)/full.jpg", 36, 48},
		{"webp source orientation", "full.webp", "webp", "fit-in/48x48/full.webp", 36, 48},
		{"jpeg color profile", "full-icc.jpg", "jpeg", "fit-in/48x48/full-icc.jpg", 36, 48},
		{"webp color profile", "full-icc.jpg", "webp", "fit-in/48x48/filters:format(webp)/full-icc.jpg", 36, 48},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := renderAttributionFixture(t, []Option{WithStripMetadata(true)}, tt.fixture, tt.path)
			fresh := renderAttributionFixture(t, keepAttributionOptions(), tt.fixture, tt.path)
			assertSamePixels(t, fresh, old)
			verifyAttributionOutput(t, tt.format, fresh, wantFull)
			img, err := vips.NewImageFromBuffer(fresh, nil)
			require.NoError(t, err)
			defer img.Close()
			assert.Equal(t, tt.width, img.Width())
			assert.Equal(t, tt.height, img.PageHeight())
			assert.True(t, img.Orientation() == 0 || img.Orientation() == 1,
				"libvips sees orientation %d after export", img.Orientation())
		})
	}
}

func TestKeepAttributionCompatibility(t *testing.T) {
	t.Run("strip metadata without new option strips everything", func(t *testing.T) {
		out := renderAttributionFixture(t, []Option{WithStripMetadata(true)}, "full.jpg", "fit-in/100x100/full.jpg")
		meta := collectTestJPEG(t, out)
		assert.Equal(t, 0, meta.exifCount)
		assert.Equal(t, 0, meta.xmpCount)
		assert.Equal(t, 0, meta.iptcCount)
		assert.False(t, meta.hasICC)
		assertNoForbiddenBytes(t, out)
	})
	t.Run("no options keeps all metadata as before", func(t *testing.T) {
		out := renderAttributionFixture(t, nil, "full.jpg", "fit-in/100x100/full.jpg")
		assert.Contains(t, string(out), "SYNTHETIC-MAKERNOTE-PRIVATE")
		assert.Contains(t, string(out), "SERIAL-123456")
		assert.Contains(t, string(out), "Sensitive Keyword")
		meta := collectTestJPEG(t, out)
		require.NotNil(t, meta.exifPayload)
		info := parseTestTIFF(t, meta.exifPayload)
		assert.True(t, info.hasGPS, "legacy path keeps GPS")
		assert.True(t, info.hasThumb, "legacy path keeps EXIF thumbnail")
		assert.Equal(t, 1, info.orientation,
			"the legacy path rotates the pixels and writes orientation 1")
	})
	t.Run("keep attribution implies stripping", func(t *testing.T) {
		out := renderAttributionFixture(t, []Option{WithKeepAttribution(true)}, "full.jpg", "fit-in/100x100/full.jpg")
		verifyAttributionOutput(t, "jpeg", out, wantFull)
	})
	t.Run("explicit strip_metadata wins", func(t *testing.T) {
		path := "fit-in/100x100/filters:strip_metadata()/full.jpg"
		out := renderAttributionFixture(t, keepAttributionOptions(), "full.jpg", path)
		meta := collectTestJPEG(t, out)
		assert.Equal(t, 0, meta.exifCount)
		assert.Equal(t, 0, meta.xmpCount)
		assert.Equal(t, 0, meta.iptcCount)
		assert.False(t, meta.hasICC)
		assertNoForbiddenBytes(t, out)
	})
	t.Run("explicit strip_exif wins", func(t *testing.T) {
		path := "fit-in/100x100/filters:strip_exif()/full.jpg"
		out := renderAttributionFixture(t, keepAttributionOptions(), "full.jpg", path)
		meta := collectTestJPEG(t, out)
		assert.Equal(t, 0, meta.exifCount)
		assert.Equal(t, 0, meta.xmpCount)
		assert.Equal(t, 0, meta.iptcCount)
		assert.False(t, meta.hasICC)
		assertNoForbiddenBytes(t, out)
	})
	t.Run("max_bytes retry keeps the whitelist", func(t *testing.T) {
		path := "fit-in/100x100/filters:max_bytes(200):format(jpeg)/full.jpg"
		out := renderAttributionFixture(t, keepAttributionOptions(), "full.jpg", path)
		meta := collectTestJPEG(t, out)
		require.Equal(t, 1, meta.exifCount)
		require.Equal(t, 1, meta.xmpCount)
		require.Equal(t, 1, meta.iptcCount)
		verifyAttributionOutput(t, "jpeg", out, wantFull)
	})
	t.Run("strip_exif with keep attribution alone", func(t *testing.T) {
		path := "fit-in/100x100/filters:strip_exif()/full.jpg"
		out := renderAttributionFixture(t, []Option{WithKeepAttribution(true)}, "full.jpg", path)
		meta := collectTestJPEG(t, out)
		assert.Equal(t, 0, meta.exifCount)
		assert.Equal(t, 0, meta.xmpCount)
		assert.Equal(t, 0, meta.iptcCount)
	})
}

func TestKeepAttributionCorruptAndHuge(t *testing.T) {
	t.Run("corrupt metadata does not fail the image", func(t *testing.T) {
		out := renderAttributionFixture(t, keepAttributionOptions(), "corrupt.jpg", "fit-in/100x100/corrupt.jpg")
		img, err := vips.NewImageFromBuffer(out, nil)
		require.NoError(t, err)
		defer img.Close()
		assert.Equal(t, vips.ImageTypeJpeg, img.Format())
		assertNoForbiddenBytes(t, out)
		meta := collectTestJPEG(t, out)
		if meta.exifPayload != nil {
			info := parseTestTIFF(t, meta.exifPayload)
			assert.Empty(t, info.forbidden)
			assert.False(t, info.hasGPS)
		}
		if meta.xmpPayload != nil {
			info := parseTestXMP(t, meta.xmpPayload)
			assert.Empty(t, info.forbidden)
		}
	})
	t.Run("huge metadata is bounded", func(t *testing.T) {
		out := renderAttributionFixture(t, keepAttributionOptions(), "huge.jpg", "fit-in/100x100/huge.jpg")
		assert.Less(t, len(out), 125920, "output should not carry the huge source blocks")
		assertNoForbiddenBytes(t, out)
		meta := collectTestJPEG(t, out)
		require.NotNil(t, meta.exifPayload)
		require.NotNil(t, meta.xmpPayload)
		require.NotNil(t, meta.iptcPayloads)
		exifInfo := parseTestTIFF(t, meta.exifPayload)
		assert.Empty(t, exifInfo.forbidden)
		assert.False(t, exifInfo.hasGPS)
		assert.False(t, exifInfo.hasThumb)
		assert.NotEmpty(t, exifInfo.artist)
		assert.LessOrEqual(t, len(exifInfo.artist), maxAttributionFieldBytes)
		assert.LessOrEqual(t, len(exifInfo.copyright), maxAttributionFieldBytes)
		xmpInfo := parseTestXMP(t, meta.xmpPayload)
		assert.Empty(t, xmpInfo.forbidden)
		require.NotEmpty(t, xmpInfo.creators)
		for _, a := range xmpInfo.creators {
			assert.LessOrEqual(t, len(a), maxAttributionFieldBytes)
		}
		assert.LessOrEqual(t, len(xmpInfo.rights), maxAttributionFieldBytes)
		assert.LessOrEqual(t, len(xmpInfo.credit), maxAttributionFieldBytes)
		iptcInfo := parseTestIPTC(t, meta.iptcPayloads[0])
		assert.Empty(t, iptcInfo.forbidden)
		require.NotEmpty(t, iptcInfo.byLines)
		for _, a := range iptcInfo.byLines {
			assert.LessOrEqual(t, len(a), maxAttributionFieldBytes)
		}
		assert.LessOrEqual(t, len(iptcInfo.credit), maxAttributionFieldBytes)
		assert.LessOrEqual(t, len(iptcInfo.copyright), maxAttributionFieldBytes)
	})
	t.Run("parsers reject malformed and oversized blocks", func(t *testing.T) {
		artist, copyright := parseExifAttribution([]byte("II*\x00\x08\x00\x00\x00\x01\x00\x3b\x01\x02\x00\xff\xff\xff\xff\x08\x00\x00\x00"))
		assert.Empty(t, artist)
		assert.Empty(t, copyright)

		hugeXMP := append([]byte("<x:xmpmeta><dc:creator>"), bytes.Repeat([]byte("A"), maxAttributionInputBytes+16)...)
		hugeXMP = append(hugeXMP, []byte("</dc:creator></x:xmpmeta>")...)
		xmpInfo := parseXmpAttribution(hugeXMP)
		assert.Empty(t, xmpInfo.Authors)
		assert.Empty(t, xmpInfo.Credit)
		assert.Empty(t, xmpInfo.Copyright)

		badXML := parseXmpAttribution([]byte("<x:xmpmeta><unclosed><dc:creator>Author"))
		assert.Empty(t, badXML.Authors)

		truncatedIPTC := []byte("Photoshop 3.0\x00" + "8BIM\x04\x04\x00\x00\xff\xff\xff\xff" + "\x1c\x02\x50\x80\x04\xff\xff\xff\xff")
		iptcInfo := parseIptcAttribution(truncatedIPTC)
		assert.Empty(t, iptcInfo.Authors)
		assert.Empty(t, iptcInfo.Credit)
		assert.Empty(t, iptcInfo.Copyright)

		artist, copyright = parseExifAttribution([]byte("not exif at all"))
		assert.Empty(t, artist)
		assert.Empty(t, copyright)
	})
}

func testExifASCIITIFF(tag uint16, value string) []byte {
	data := append([]byte(value), 0)
	offset := 8 + 2 + 12 + 4
	out := make([]byte, 0, offset+len(data))
	out = append(out, 'I', 'I')
	out = binary.LittleEndian.AppendUint16(out, 42)
	out = binary.LittleEndian.AppendUint32(out, 8)
	out = binary.LittleEndian.AppendUint16(out, 1)
	out = binary.LittleEndian.AppendUint16(out, tag)
	out = binary.LittleEndian.AppendUint16(out, 2) // ASCII
	out = binary.LittleEndian.AppendUint32(out, uint32(len(data)))
	out = binary.LittleEndian.AppendUint32(out, uint32(offset))
	out = binary.LittleEndian.AppendUint32(out, 0)
	return append(out, data...)
}

func TestParseExifAttributionDoesNotSplitUTF8(t *testing.T) {
	long := strings.Repeat("ю", 600) // 1200 bytes: longer than maxAttributionFieldBytes
	artist, copyright := parseExifAttribution(testExifASCIITIFF(exifTagArtist, long))
	assert.Empty(t, copyright)
	assert.Equal(t, long, artist)
	assert.True(t, utf8.ValidString(artist))
	assert.LessOrEqual(t, len(limitAttributionText(artist)), maxAttributionFieldBytes)
}

func TestAttributionLimitsAuthors(t *testing.T) {
	var xmp strings.Builder
	xmp.WriteString(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="` + rdfNS +
		`"><rdf:Description rdf:about="" xmlns:dc="` + xmpNS + `"><dc:creator><rdf:Seq>`)
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&xmp, "<rdf:li>Author %d</rdf:li>", i)
	}
	xmp.WriteString(`</rdf:Seq></dc:creator></rdf:Description></rdf:RDF></x:xmpmeta>`)
	assert.Len(t, parseXmpAttribution([]byte(xmp.String())).Authors, maxAttributionAuthors)

	authors := make([]string, 100)
	for i := range authors {
		authors[i] = fmt.Sprintf("Author %d", i)
	}
	iptc := buildAttributionIptc(attribution{Authors: authors})
	assert.Len(t, parseIptcAttribution(iptc).Authors, maxAttributionAuthors)
	assert.Len(t, appendUniqueAttribution(nil, authors...), maxAttributionAuthors)
}

func TestStripExifRemovesLegacyMetadataFields(t *testing.T) {
	load := func(path string) *vips.Image {
		img, err := vips.NewImageFromFile(path, nil)
		require.NoError(t, err)
		return img
	}

	t.Run("stripExif", func(t *testing.T) {
		img := load(attributionFixturePath("full.jpg"))
		defer img.Close()
		img.SetBlob("ipct-data", []byte("legacy IPTC"))
		img.SetBlob("xml", []byte("legacy XML"))
		_, err := stripExif(context.Background(), img, nil)
		require.NoError(t, err)
		assert.False(t, img.HasField("ipct-data"))
		assert.False(t, img.HasField("xml"))
	})

	t.Run("stripExifKeepingGainmap", func(t *testing.T) {
		if !vips.HasOperation("uhdrload") {
			t.Skip("libvips is built without libultrahdr")
		}
		img := load(filepath.Join(testDataDir, "ultra-hdr.jpg"))
		defer img.Close()
		img.SetBlob("ipct-data", []byte("legacy IPTC"))
		img.SetBlob("xml", []byte("legacy XML"))
		require.NoError(t, stripExifKeepingGainmap(img))
		assert.False(t, img.HasField("ipct-data"))
		assert.False(t, img.HasField("xml"))
	})

	t.Run("removeAttributionFields", func(t *testing.T) {
		img := load(attributionFixturePath("full.jpg"))
		defer img.Close()
		img.SetBlob("ipct-data", []byte("legacy IPTC"))
		img.SetBlob("xml", []byte("legacy XML"))
		removeAttributionFields(img)
		assert.False(t, img.HasField("ipct-data"))
		assert.False(t, img.HasField("xml"))
	})
}

func TestKeepAttributionMultipleAuthorsAndXMLCharacters(t *testing.T) {
	out := renderAttributionFixture(t, keepAttributionOptions(), "cyrillic.jpg", "fit-in/100x100/cyrillic.jpg")
	meta := collectTestJPEG(t, out)
	xmp := parseTestXMP(t, meta.xmpPayload)
	require.Len(t, xmp.creators, 2)
	assert.Equal(t, "Иван Автор", xmp.creators[0])
	assert.Equal(t, "Мария & <Соавтор>", xmp.creators[1])
	assert.Contains(t, string(meta.xmpPayload), "Мария &amp; &lt;Соавтор&gt;",
		"XML special characters must be escaped")
	iptc := parseTestIPTC(t, meta.iptcPayloads[0])
	require.Len(t, iptc.byLines, 2)
	assert.Equal(t, []string{"Иван Автор", "Мария & <Соавтор>"}, iptc.byLines)
	exif := parseTestTIFF(t, meta.exifPayload)
	assert.Equal(t, "Иван Автор; Мария & <Соавтор>", exif.artist)
}

func TestKeepAttributionOption(t *testing.T) {
	v := NewProcessor(WithKeepAttribution(true))
	assert.True(t, v.KeepAttribution)
	v2 := NewProcessor()
	assert.False(t, v2.KeepAttribution)
}

func TestKeepAttributionEmptyExifArtistCopyright(t *testing.T) {
	out := renderAttributionFixture(t, keepAttributionOptions(), "empty-artist.jpg", "fit-in/100x100/empty-artist.jpg")
	for _, marker := range []string{"[None]", "Photographer", "Editor", "ASCII", "components"} {
		assert.False(t, bytes.Contains(out, []byte(marker)), "output leaked libvips service text %q", marker)
	}
	meta := collectTestJPEG(t, out)
	assert.Equal(t, 0, meta.exifCount, "empty Artist/Copyright must not create EXIF")
	assert.Equal(t, 0, meta.xmpCount, "empty Artist/Copyright must not create XMP")
	assert.Equal(t, 0, meta.iptcCount, "empty Artist/Copyright must not create IPTC")
}

func TestExtractAttributionEmptyExif(t *testing.T) {
	img, err := vips.NewImageFromFile(attributionFixturePath("empty-artist.jpg"), nil)
	require.NoError(t, err)
	defer img.Close()
	got := extractAttribution(img)
	assert.Empty(t, got.Authors)
	assert.Empty(t, got.Credit)
	assert.Empty(t, got.Copyright)
	assert.Empty(t, got.Licensors)
	assert.Empty(t, got.WebStatement)
	assert.Empty(t, got.DigitalSourceType)
}

func TestKeepAttributionAttributeFormFixture(t *testing.T) {
	for _, format := range []string{"jpeg", "webp", "avif"} {
		t.Run(format, func(t *testing.T) {
			out := renderAttributionFixture(t, keepAttributionOptions(), "attributes.jpg", testPath(format, "attributes.jpg"))
			verifyAttributionOutput(t, format, out, wantAttribute)
		})
	}
}

func TestKeepAttributionCropPaths(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{"manual crop", "10x5:50x40/32x24/filters:format(%s)/full.jpg"},
		{"manual crop with fit-in", "10x5:50x40/fit-in/32x32/filters:format(%s)/full.jpg"},
		{"manual crop with fit-in and resize", "10x5:50x40/fit-in/32x32/16x12/filters:format(%s)/full.jpg"},
		{"fit-in with percentage coordinates", "0.1x0.1:0.8x0.8/fit-in/32x32/filters:format(%s)/full.jpg"},
		{"smart crop", "32x24/smart/filters:format(%s)/full.jpg"},
	}
	for _, tc := range cases {
		for _, format := range []string{"jpeg", "webp", "avif"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				out := renderAttributionFixture(t, keepAttributionOptions(), "full.jpg", fmt.Sprintf(tc.path, format))
				verifyAttributionOutput(t, format, out, wantFull)
			})
		}
	}
}

func TestAttributionURLSanitization(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want string
	}{
		{"https://example.com/a?x=1&y=2", "https://example.com/a?x=1&y=2"},
		{"HTTP://example.com/path", "HTTP://example.com/path"},
		{" http://example.com/ ", "http://example.com/"},
		{"ftp://example.com/a", ""},
		{"javascript:alert(1)", ""},
		{"//example.com/a", ""},
		{"/relative", ""},
		{"http://user:pass@example.com/a", ""},
		{"http://example.com/a b", ""},
		{"http://", ""},
		{"", ""},
	} {
		assert.Equal(t, tt.want, sanitizeAttributionURL(tt.in), "url %q", tt.in)
	}
	for _, tt := range []struct {
		in   string
		want string
	}{
		{"http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture", "http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture"},
		{"https://cv.iptc.org/newscodes/digitalsourcetype/trainedAlgorithmicMedia", "https://cv.iptc.org/newscodes/digitalsourcetype/trainedAlgorithmicMedia"},
		{"http://cv.iptc.org/newscodes/digitalsourcetype/", ""},
		{"http://cv.iptc.org/newscodes/digitalsourcetype", ""},
		{"http://cv.iptc.org/newscodes/digitalsourcetype/x?y=1", ""},
		{"http://cv.iptc.org/newscodes/digitalsourcetype/x#frag", ""},
		{"http://example.com/newscodes/digitalsourcetype/x", ""},
		{"http://cv.iptc.org/other/x", ""},
		{"not a uri", ""},
		{"ftp://cv.iptc.org/newscodes/digitalsourcetype/x", ""},
	} {
		assert.Equal(t, tt.want, sanitizeDigitalSourceType(tt.in), "source type %q", tt.in)
	}
}

func TestParseXmpAttributionNewFields(t *testing.T) {
	t.Run("element form with arbitrary prefixes", func(t *testing.T) {
		raw := `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>` +
			`<xx:xmpmeta xmlns:xx="adobe:ns:meta/"><rr:RDF xmlns:rr="` + rdfNS + `">` +
			`<rr:Description rr:about="" xmlns:d="` + xmpNS + `" xmlns:ph="` + psNS +
			`" xmlns:xr="` + xmpRightsNS + `" xmlns:ie="` + iptcExtNS + `" xmlns:pl="` + plusNS +
			`" xmlns:fake="http://example.com/ns" fake:WebStatement="https://evil.example">` +
			`<d:creator><rr:Seq><rr:li>Element Author</rr:li></rr:Seq></d:creator>` +
			`<d:rights><rr:Alt><rr:li xml:lang="x-default">Element Rights</rr:li></rr:Alt></d:rights>` +
			`<ph:Credit>Element Credit</ph:Credit>` +
			`<xr:WebStatement>https://rights.example/element</xr:WebStatement>` +
			`<ie:DigitalSourceType>http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture</ie:DigitalSourceType>` +
			`<pl:Licensor><rr:Seq><rr:li rr:parseType="Resource">` +
			`<pl:LicensorName>Element Licensor</pl:LicensorName>` +
			`<pl:LicensorURL>https://license.example/element</pl:LicensorURL>` +
			`<pl:LicensorEmail>secret@example.com</pl:LicensorEmail>` +
			`<pl:LicensorTelephone1>+70000000000</pl:LicensorTelephone1>` +
			`<pl:LicensorStreetAddress>1 Secret Street</pl:LicensorStreetAddress>` +
			`</rr:li></rr:Seq></pl:Licensor>` +
			`</rr:Description></rr:RDF></xx:xmpmeta>`
		assert.Equal(t, attribution{
			Authors:           []string{"Element Author"},
			Credit:            "Element Credit",
			Copyright:         "Element Rights",
			Licensors:         []attributionLicensor{{Name: "Element Licensor", URL: "https://license.example/element"}},
			WebStatement:      "https://rights.example/element",
			DigitalSourceType: "http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture",
		}, parseXmpAttribution([]byte(raw)))
	})

	t.Run("rdf attribute form", func(t *testing.T) {
		raw := `<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about=""` +
			` xmlns:d="` + xmpNS + `" xmlns:ph="` + psNS + `" xmlns:xr="` + xmpRightsNS +
			`" xmlns:ie="` + iptcExtNS + `" xmlns:pl="` + plusNS + `"` +
			` d:creator="Attr Author" d:rights="Attr Rights" ph:Credit="Attr Credit"` +
			` xr:WebStatement="https://rights.example/attr"` +
			` ie:DigitalSourceType="http://cv.iptc.org/newscodes/digitalsourcetype/humanEdits"` +
			` pl:LicensorName="Attr Licensor" pl:LicensorURL="https://license.example/attr"` +
			` pl:LicensorEmail="secret@example.com" ie:PersonInImage="Secret Person"/>` +
			`</rdf:RDF>`
		assert.Equal(t, attribution{
			Authors:           []string{"Attr Author"},
			Credit:            "Attr Credit",
			Copyright:         "Attr Rights",
			Licensors:         []attributionLicensor{{Name: "Attr Licensor", URL: "https://license.example/attr"}},
			WebStatement:      "https://rights.example/attr",
			DigitalSourceType: "http://cv.iptc.org/newscodes/digitalsourcetype/humanEdits",
		}, parseXmpAttribution([]byte(raw)))
	})

	t.Run("licensor resource element", func(t *testing.T) {
		raw := `<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about="" xmlns:pl="` + plusNS + `">` +
			`<pl:Licensor rdf:parseType="Resource">` +
			`<pl:LicensorName>Resource Licensor</pl:LicensorName>` +
			`<pl:LicensorURL>https://license.example/resource</pl:LicensorURL>` +
			`<pl:LicensorEmail>secret@example.com</pl:LicensorEmail>` +
			`</pl:Licensor></rdf:Description></rdf:RDF>`
		assert.Equal(t, []attributionLicensor{{
			Name: "Resource Licensor",
			URL:  "https://license.example/resource",
		}}, parseXmpAttribution([]byte(raw)).Licensors)
	})

	t.Run("licensor item attributes", func(t *testing.T) {
		raw := `<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about="" xmlns:pl="` + plusNS + `">` +
			`<pl:Licensor><rdf:Bag><rdf:li pl:LicensorName="Bag Licensor"` +
			` pl:LicensorURL="https://license.example/bag" pl:LicensorEmail="secret@example.com"/>` +
			`</rdf:Bag></pl:Licensor></rdf:Description></rdf:RDF>`
		assert.Equal(t, []attributionLicensor{{
			Name: "Bag Licensor",
			URL:  "https://license.example/bag",
		}}, parseXmpAttribution([]byte(raw)).Licensors)
	})

	t.Run("licensor bag is bounded", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about="" xmlns:pl="` + plusNS + `"><pl:Licensor><rdf:Bag>`)
		for i := range maxAttributionLicensors + 3 {
			fmt.Fprintf(&b, `<rdf:li rdf:parseType="Resource"><pl:LicensorName>Licensor %d</pl:LicensorName></rdf:li>`, i)
		}
		b.WriteString(`</rdf:Bag></pl:Licensor></rdf:Description></rdf:RDF>`)
		assert.Len(t, parseXmpAttribution([]byte(b.String())).Licensors, maxAttributionLicensors)
	})

	t.Run("nested ignored properties do not leak", func(t *testing.T) {
		raw := `<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about=""` +
			` xmlns:d="` + xmpNS + `" xmlns:pl="` + plusNS + `">` +
			`<pl:Licensor><rdf:Seq><rdf:li rdf:parseType="Resource">` +
			`<pl:LicensorEmail><pl:LicensorName>Smuggled</pl:LicensorName></pl:LicensorEmail>` +
			`</rdf:li></rdf:Seq></pl:Licensor>` +
			`<d:creator><rdf:Seq><rdf:li>Good<smuggle:bad xmlns:smuggle="http://example.com/x">Bad</smuggle:bad></rdf:li></rdf:Seq></d:creator>` +
			`</rdf:Description></rdf:RDF>`
		got := parseXmpAttribution([]byte(raw))
		assert.Empty(t, got.Licensors)
		assert.Equal(t, []string{"Good"}, got.Authors)
	})

	t.Run("deep xml nesting is truncated", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about="" xmlns:d="` + xmpNS + `">`)
		for range maxXmpDepth + 10 {
			b.WriteString("<a>")
		}
		b.WriteString(`<d:creator><rdf:Seq><rdf:li>Too Deep</rdf:li></rdf:Seq></d:creator>`)
		for range maxXmpDepth + 10 {
			b.WriteString("</a>")
		}
		b.WriteString(`</rdf:Description></rdf:RDF>`)
		assert.Empty(t, parseXmpAttribution([]byte(b.String())).Authors)
	})

	t.Run("invalid links are dropped", func(t *testing.T) {
		raw := `<rdf:RDF xmlns:rdf="` + rdfNS + `"><rdf:Description rdf:about=""` +
			` xmlns:xr="` + xmpRightsNS + `" xmlns:ie="` + iptcExtNS + `" xmlns:pl="` + plusNS + `"` +
			` xr:WebStatement="ftp://example.com/x"` +
			` ie:DigitalSourceType="http://cv.iptc.org/newscodes/digitalsourcetype/"` +
			` pl:LicensorName="Bad URL Licensor" pl:LicensorURL="javascript:alert(1)"/>` +
			`</rdf:RDF>`
		got := parseXmpAttribution([]byte(raw))
		assert.Empty(t, got.WebStatement)
		assert.Empty(t, got.DigitalSourceType)
		assert.Equal(t, []attributionLicensor{{Name: "Bad URL Licensor"}}, got.Licensors)
	})
}

func TestBuildAttributionXmpUsesElementsAndAttributes(t *testing.T) {
	xmp := buildAttributionXmp(attribution{
		Authors:   []string{"Author & <Co>"},
		Credit:    "Credit",
		Copyright: "Rights",
		Licensors: []attributionLicensor{{
			Name: "Licensor & <Co>",
			URL:  "https://license.example/?a=1&b=2",
		}},
		WebStatement:      "https://rights.example/?a=1&b=2",
		DigitalSourceType: "http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture",
	})
	require.NotEmpty(t, xmp)
	info := parseTestXMP(t, xmp)
	assert.Empty(t, info.forbidden)
	assert.Equal(t, []string{"Author & <Co>"}, info.creators)
	assert.Equal(t, "Credit", info.credit)
	assert.Equal(t, "Rights", info.rights)
	assert.Equal(t, []testLicensor{{name: "Licensor & <Co>", url: "https://license.example/?a=1&b=2"}}, info.licensors)
	assert.Equal(t, "https://rights.example/?a=1&b=2", info.webStatement)
	assert.Equal(t, "http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture", info.digitalSourceType)
	text := string(xmp)
	assert.Contains(t, text, "<plus:LicensorName>Licensor &amp; &lt;Co&gt;</plus:LicensorName>")
	assert.Contains(t, text, ` xmpRights:WebStatement="https://rights.example/?a=1&amp;b=2"`)
	assert.Contains(t, text, `Iptc4xmpExt:DigitalSourceType="http://cv.iptc.org/newscodes/digitalsourcetype/digitalCapture"`)
}
