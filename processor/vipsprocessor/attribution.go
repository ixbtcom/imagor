package vipsprocessor

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"io"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	vips "github.com/cshum/vipsgen/v2/vips818"
)

// Attribution metadata is the subset of image metadata that identifies the
// author and the rights holder. It is written back from a whitelist rather
// than copied: GPS coordinates, serial numbers, exposure data, EXIF
// thumbnails and MakerNote are never carried across, even inside an XMP or
// IPTC block that originally held them.
const (
	// maxAttributionFieldBytes bounds each name, credit, copyright and link
	// value. The values end up in small JPEG segments and in XMP packets, so a
	// source block cannot make an otherwise small thumbnail huge.
	maxAttributionFieldBytes = 1024
	// maxAttributionAuthors bounds how many authors one image can carry.
	maxAttributionAuthors = 16
	// maxAttributionLicensors bounds the plus:Licensor bag. Three covers the
	// common case and keeps a crafted source block from growing the XMP packet.
	maxAttributionLicensors = 3
	// maxAttributionInputBytes bounds the metadata blocks parsed below. Larger
	// blocks are ignored rather than decoded, and the image itself is always
	// produced.
	maxAttributionInputBytes = 1 << 20
	// maxXmpDepth bounds XML nesting while parsing an XMP packet. XMP is a
	// shallow format; deeper input is truncated instead of spending work on a
	// crafted document.
	maxXmpDepth = 128

	dcNamespace        = "http://purl.org/dc/elements/1.1/"
	rdfNamespace       = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	photoshopNamespace = "http://ns.adobe.com/photoshop/1.0/"
	plusNamespace      = "http://ns.useplus.org/ldf/xmp/1.0/"
	xmpRightsNamespace = "http://ns.adobe.com/xap/1.0/rights/"
	iptcExtNamespace   = "http://iptc.org/std/Iptc4xmpExt/2008-02-29/"
	xmlNamespace       = "http://www.w3.org/XML/1998/namespace"
	// iptcSourceTypeHost and iptcSourceTypePath identify the IPTC
	// digitalsourcetype vocabulary that Iptc4xmpExt:DigitalSourceType points at.
	iptcSourceTypeHost  = "cv.iptc.org"
	iptcSourceTypePath  = "/newscodes/digitalsourcetype/"
	exifTagArtist       = 0x013B
	exifTagCopyright    = 0x8298
	iptcTagByLine       = 80
	iptcTagCredit       = 110
	iptcTagCopyright    = 116
	iptcTagCodedCharSet = 90
	iptcPhotoshopIIM    = 0x0404
)

// attribution is the restricted metadata set a keep-attribution export writes.
type attribution struct {
	Authors           []string
	Credit            string
	Copyright         string
	Licensors         []attributionLicensor
	WebStatement      string
	DigitalSourceType string
}

// attributionLicensor is one plus:Licensor structure. Only the name and the
// URL are kept; the email, phone, address and ID fields in the same structure
// are personal data and are never copied.
type attributionLicensor struct {
	Name string
	URL  string
}

// extractAttribution reads the whitelist from an already loaded image. It is
// called after the URL filters have run, so strip_exif() has removed the
// blocks by then and the export writes none of them back.
func extractAttribution(img *vips.Image) attribution {
	var exif attribution
	if raw, err := img.GetBlob("exif-data"); err == nil {
		artist, copyright := parseExifAttribution(raw)
		exif.Authors = splitExifAuthors(artist)
		exif.Copyright = copyright
	}

	var xmp attribution
	if raw, err := img.GetBlob("xmp-data"); err == nil {
		xmp = parseXmpAttribution(raw)
	}
	var iptc attribution
	if raw, err := img.GetBlob("iptc-data"); err == nil {
		iptc = parseIptcAttribution(raw)
	} else if raw, err := img.GetBlob("ipct-data"); err == nil {
		// Older libvips releases attached the same block under this misspelt
		// name.
		iptc = parseIptcAttribution(raw)
	}

	// XMP first, then IPTC, then EXIF: XMP carries the most complete
	// multi-valued property, and IPTC/EXIF add only authors XMP does not have.
	var out attribution
	out.Authors = appendUniqueAttribution(out.Authors, xmp.Authors...)
	out.Authors = appendUniqueAttribution(out.Authors, iptc.Authors...)
	out.Authors = appendUniqueAttribution(out.Authors, exif.Authors...)
	out.Credit = firstNonEmpty(xmp.Credit, iptc.Credit)
	out.Copyright = firstNonEmpty(xmp.Copyright, iptc.Copyright, exif.Copyright)
	out.Licensors = appendUniqueLicensors(out.Licensors, xmp.Licensors...)
	out.WebStatement = firstNonEmpty(xmp.WebStatement)
	out.DigitalSourceType = firstNonEmpty(xmp.DigitalSourceType)
	out.normalize()
	return out
}

func splitExifAuthors(value string) []string {
	out := make([]string, 0, maxAttributionAuthors)
	for _, part := range strings.Split(value, ";") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
		if len(out) == maxAttributionAuthors {
			break
		}
	}
	return out
}

func appendUniqueAttribution(dst []string, values ...string) []string {
	for _, value := range values {
		if len(dst) >= maxAttributionAuthors {
			break
		}
		value = limitAttributionText(value)
		if value == "" {
			continue
		}
		found := false
		for _, existing := range dst {
			if existing == value {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, value)
		}
	}
	return dst
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = limitAttributionText(value); value != "" {
			return value
		}
	}
	return ""
}

func appendUniqueLicensors(dst []attributionLicensor, values ...attributionLicensor) []attributionLicensor {
	for _, value := range values {
		if len(dst) >= maxAttributionLicensors {
			break
		}
		value.Name = limitAttributionText(value.Name)
		value.URL = sanitizeAttributionURL(value.URL)
		if value.Name == "" && value.URL == "" {
			continue
		}
		found := false
		for _, existing := range dst {
			if existing == value {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, value)
		}
	}
	return dst
}

func (a *attribution) normalize() {
	a.Credit = limitAttributionText(a.Credit)
	a.Copyright = limitAttributionText(a.Copyright)
	a.WebStatement = sanitizeAttributionURL(a.WebStatement)
	a.DigitalSourceType = sanitizeDigitalSourceType(a.DigitalSourceType)
	authors := a.Authors[:0]
	for _, author := range a.Authors {
		author = limitAttributionText(author)
		if author == "" {
			continue
		}
		duplicate := false
		for _, existing := range authors {
			if existing == author {
				duplicate = true
				break
			}
		}
		if !duplicate {
			authors = append(authors, author)
		}
		if len(authors) == maxAttributionAuthors {
			break
		}
	}
	a.Authors = authors
	a.Licensors = appendUniqueLicensors(nil, a.Licensors...)
}

// limitAttributionText makes a value valid UTF-8, trims the surrounding
// whitespace and NULs, and bounds it without splitting a rune.
func limitAttributionText(value string) string {
	value = strings.ToValidUTF8(value, "")
	value = strings.Trim(value, "\x00")
	value = strings.TrimSpace(value)
	if len(value) <= maxAttributionFieldBytes {
		return value
	}
	n := maxAttributionFieldBytes
	for n > 0 && !utf8.RuneStart(value[n]) {
		n--
	}
	return strings.TrimSpace(value[:n])
}

// sanitizeAttributionURL keeps only an absolute http or https link. A link is
// copied into the output XMP, so other schemes, credentials and control
// characters are rejected rather than rewritten.
func sanitizeAttributionURL(value string) string {
	value = limitAttributionText(value)
	if value == "" {
		return ""
	}
	for _, r := range value {
		if r <= 0x20 || r == 0x7f {
			return ""
		}
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return value
	default:
		return ""
	}
}

// sanitizeDigitalSourceType keeps only a URI from the IPTC digitalsourcetype
// vocabulary. The property is defined as a controlled-vocabulary URI, and
// checking it keeps arbitrary source text out of the output.
func sanitizeDigitalSourceType(value string) string {
	value = sanitizeAttributionURL(value)
	if value == "" {
		return ""
	}
	u, err := url.Parse(value)
	if err != nil || !strings.EqualFold(u.Host, iptcSourceTypeHost) {
		return ""
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	if !strings.HasPrefix(u.Path, iptcSourceTypePath) || len(u.Path) <= len(iptcSourceTypePath) {
		return ""
	}
	return value
}

// decodeMetadataText decodes an arbitrary metadata string as UTF-8, falling
// back to Latin-1 for legacy IPTC and EXIF blocks.
func decodeMetadataText(raw []byte) string {
	raw = bytes.TrimRight(raw, "\x00")
	if utf8.Valid(raw) {
		return string(raw)
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, c := range raw {
		b.WriteRune(rune(c))
	}
	return b.String()
}

// parseExifAttribution reads IFD0 Artist and Copyright only. It never follows
// the Exif, GPS or thumbnail IFDs, and bounds every read.
func parseExifAttribution(raw []byte) (artist, copyright string) {
	if len(raw) == 0 || len(raw) > maxAttributionInputBytes {
		return "", ""
	}
	raw = bytes.TrimPrefix(raw, []byte("Exif\x00\x00"))
	if len(raw) < 8 {
		return "", ""
	}
	var bo binary.ByteOrder
	switch string(raw[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return "", ""
	}
	if bo.Uint16(raw[2:4]) != 42 {
		return "", ""
	}
	ifdOffset := int(bo.Uint32(raw[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > len(raw) {
		return "", ""
	}
	count := int(bo.Uint16(raw[ifdOffset : ifdOffset+2]))
	if count <= 0 || count > (len(raw)-ifdOffset-6)/12 {
		return "", ""
	}
	for i := range count {
		p := ifdOffset + 2 + i*12
		tag := bo.Uint16(raw[p : p+2])
		if tag != exifTagArtist && tag != exifTagCopyright {
			continue
		}
		typ := bo.Uint16(raw[p+2 : p+4])
		if typ != 2 {
			continue
		}
		n := int(bo.Uint32(raw[p+4 : p+8]))
		if n <= 0 {
			continue
		}
		var value []byte
		if n <= 4 {
			value = raw[p+8 : p+8+n]
		} else {
			valueOffset := int(bo.Uint32(raw[p+8 : p+12]))
			if valueOffset < 0 || valueOffset > len(raw) || n > len(raw)-valueOffset {
				continue
			}
			// Decode the whole bounded block before limiting the text:
			// truncating bytes first could split a UTF-8 rune and make the
			// decoder fall back to Latin-1.
			value = raw[valueOffset : valueOffset+n]
		}
		text := exifStringValue(value)
		if tag == exifTagArtist {
			artist = text
		} else {
			copyright = text
		}
	}
	return artist, copyright
}

func exifStringValue(raw []byte) string {
	raw = bytes.TrimRight(raw, "\x00")
	if bytes.IndexByte(raw, 0) >= 0 {
		var parts []string
		for _, part := range bytes.Split(raw, []byte{0}) {
			if value := decodeMetadataText(part); strings.TrimSpace(value) != "" {
				parts = append(parts, value)
			}
		}
		return strings.Join(parts, "; ")
	}
	return decodeMetadataText(raw)
}

// parseIptcAttribution reads the IPTC-NAA resource out of an APP13 Photoshop
// block and keeps By-line, Credit and Copyright Notice. It accepts a raw IIM
// block too, for loaders that expose that form.
func parseIptcAttribution(raw []byte) attribution {
	var out attribution
	if len(raw) == 0 || len(raw) > maxAttributionInputBytes {
		return out
	}
	var iim []byte
	switch {
	case bytes.HasPrefix(raw, []byte("Photoshop 3.0\x00")):
		iim = iptcIIMFromIRB(raw)
	case len(raw) >= 3 && raw[0] == 0x1C:
		iim = raw
	default:
		return out
	}
	if len(iim) == 0 {
		return out
	}
	for i := 0; i+3 <= len(iim); {
		if iim[i] != 0x1C {
			break
		}
		record, dataset := iim[i+1], iim[i+2]
		n, next, ok := iptcValueLength(iim, i+3)
		if !ok {
			break
		}
		value := decodeMetadataText(iim[next : next+n])
		i = next + n
		switch {
		case record == 2 && dataset == iptcTagByLine:
			if value != "" && len(out.Authors) < maxAttributionAuthors {
				out.Authors = append(out.Authors, value)
			}
		case record == 2 && dataset == iptcTagCredit:
			if out.Credit == "" {
				out.Credit = value
			}
		case record == 2 && dataset == iptcTagCopyright:
			if out.Copyright == "" {
				out.Copyright = value
			}
		}
	}
	return out
}

func iptcIIMFromIRB(raw []byte) []byte {
	rest := raw[len("Photoshop 3.0\x00"):]
	for len(rest) >= 12 {
		if string(rest[:4]) != "8BIM" {
			return nil
		}
		id := binary.BigEndian.Uint16(rest[4:6])
		rest = rest[6:]
		if len(rest) < 1 {
			return nil
		}
		nameLen := int(rest[0])
		paddedName := nameLen + 1
		if paddedName%2 == 1 {
			paddedName++
		}
		if paddedName > len(rest) {
			return nil
		}
		rest = rest[paddedName:]
		if len(rest) < 4 {
			return nil
		}
		size := int(binary.BigEndian.Uint32(rest[:4]))
		rest = rest[4:]
		if size < 0 || size > len(rest) {
			return nil
		}
		block := rest[:size]
		rest = rest[size:]
		if size%2 == 1 {
			if len(rest) == 0 {
				return nil
			}
			rest = rest[1:]
		}
		if id == iptcPhotoshopIIM {
			return block
		}
	}
	return nil
}

func iptcValueLength(data []byte, offset int) (length, next int, ok bool) {
	if offset >= len(data) {
		return 0, 0, false
	}
	if data[offset]&0x80 != 0 {
		n := int(data[offset] & 0x7F)
		offset++
		if n < 1 || n > 4 || offset+n > len(data) {
			return 0, 0, false
		}
		for j := range n {
			length = length<<8 | int(data[offset+j])
		}
		offset += n
	} else {
		if offset+2 > len(data) {
			return 0, 0, false
		}
		length = int(binary.BigEndian.Uint16(data[offset : offset+2]))
		offset += 2
	}
	if length < 0 || length > len(data)-offset {
		return 0, 0, false
	}
	return length, offset, true
}

type xmpListItem struct {
	lang string
	text string
}

// parseXmpAttribution reads the attribution properties from an XMP packet.
// Both element and RDF attribute serializations are accepted, and names are
// matched by namespace URI rather than by prefix. Other properties are ignored
// even when the source packet holds them: the output XMP is rebuilt from these
// values.
func parseXmpAttribution(raw []byte) attribution {
	var out attribution
	if len(raw) == 0 || len(raw) > maxAttributionInputBytes {
		return out
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	decoder.Strict = false
	var (
		depth         int
		property      string
		propertyAt    int
		propertySkip  int
		liAt          int
		liLang        string
		liText        strings.Builder
		directText    strings.Builder
		listItems     []xmpListItem
		attrAuthors   []string
		attrRights    string
		attrCredit    string
		attrStatement string
		attrSource    string

		licensorActive    bool
		licensorDepth     int
		licensorItemDepth int
		licensorSkip      int
		licensorCurrent   *attributionLicensor
		licensorField     string
		licensorFieldAt   int
		licensorFieldRes  string
		licensorFieldText strings.Builder
	)
	flushLicensor := func() {
		if licensorCurrent != nil {
			out.Licensors = appendUniqueLicensors(out.Licensors, *licensorCurrent)
			licensorCurrent = nil
		}
	}
	captureLicensorAttrs := func(attrs []xml.Attr) {
		if licensorCurrent == nil {
			licensorCurrent = &attributionLicensor{}
		}
		for _, attr := range attrs {
			if attr.Name.Space != plusNamespace {
				continue
			}
			switch attr.Name.Local {
			case "LicensorName":
				if licensorCurrent.Name == "" {
					licensorCurrent.Name = attr.Value
				}
			case "LicensorURL":
				if licensorCurrent.URL == "" {
					licensorCurrent.URL = attr.Value
				}
			}
		}
	}
	finish := func() {
		switch property {
		case "authors":
			if len(listItems) > 0 {
				for _, item := range listItems {
					if item.text != "" && len(out.Authors) < maxAttributionAuthors {
						out.Authors = append(out.Authors, item.text)
					}
				}
			} else if value := strings.TrimSpace(directText.String()); value != "" && len(out.Authors) < maxAttributionAuthors {
				out.Authors = append(out.Authors, value)
			}
		case "rights":
			out.Copyright = xmpRightsValue(listItems)
			if out.Copyright == "" {
				out.Copyright = strings.TrimSpace(directText.String())
			}
		case "credit":
			if len(listItems) > 0 {
				out.Credit = listItems[0].text
			} else {
				out.Credit = strings.TrimSpace(directText.String())
			}
		case "webStatement":
			value := strings.TrimSpace(directText.String())
			if value == "" && len(listItems) > 0 {
				value = listItems[0].text
			}
			if out.WebStatement == "" {
				out.WebStatement = sanitizeAttributionURL(value)
			}
		case "digitalSourceType":
			value := strings.TrimSpace(directText.String())
			if value == "" && len(listItems) > 0 {
				value = listItems[0].text
			}
			if out.DigitalSourceType == "" {
				out.DigitalSourceType = sanitizeDigitalSourceType(value)
			}
		}
		property = ""
		propertyAt = 0
		propertySkip = 0
		liAt = 0
		listItems = nil
		liText.Reset()
		directText.Reset()
	}
parse:
	for {
		token, err := decoder.Token()
		if err == io.EOF || err != nil {
			break
		}
		switch v := token.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXmpDepth {
				break parse
			}
			if licensorActive {
				if licensorSkip > 0 {
					continue
				}
				switch {
				case v.Name.Space == rdfNamespace && v.Name.Local == "li":
					if licensorItemDepth > 0 && depth > licensorItemDepth {
						licensorSkip = depth
						continue
					}
					if licensorCurrent != nil && (licensorCurrent.Name != "" || licensorCurrent.URL != "") {
						flushLicensor()
					}
					licensorItemDepth = depth
					captureLicensorAttrs(v.Attr)
				case v.Name.Space == rdfNamespace && v.Name.Local == "Description":
					if licensorItemDepth == 0 || depth <= licensorItemDepth {
						if licensorCurrent != nil && (licensorCurrent.Name != "" || licensorCurrent.URL != "") {
							flushLicensor()
						}
						licensorItemDepth = depth
					}
					captureLicensorAttrs(v.Attr)
				case v.Name.Space == plusNamespace && (v.Name.Local == "LicensorName" || v.Name.Local == "LicensorURL"):
					if licensorField != "" {
						licensorSkip = depth
						continue
					}
					licensorField = v.Name.Local
					licensorFieldAt = depth
					licensorFieldRes = ""
					licensorFieldText.Reset()
					for _, attr := range v.Attr {
						if attr.Name.Space == rdfNamespace && attr.Name.Local == "resource" {
							licensorFieldRes = attr.Value
						}
					}
				case v.Name.Space == rdfNamespace && (v.Name.Local == "Bag" || v.Name.Local == "Seq" || v.Name.Local == "Alt"):
					// Wrapper around rdf:li items.
				default:
					// Any other property inside plus:Licensor is not on the
					// whitelist; skip its whole subtree.
					licensorSkip = depth
				}
				continue
			}
			if property != "" {
				if propertySkip > 0 {
					continue
				}
				if v.Name.Space == rdfNamespace && v.Name.Local == "li" {
					if liAt > 0 {
						propertySkip = depth
						continue
					}
					liAt = depth
					liLang = ""
					for _, attr := range v.Attr {
						if isXMLLang(attr.Name) {
							liLang = attr.Value
						}
					}
					continue
				}
				if property == "authors" || property == "rights" {
					if v.Name.Space == rdfNamespace && (v.Name.Local == "Bag" || v.Name.Local == "Seq" || v.Name.Local == "Alt") {
						continue
					}
				}
				propertySkip = depth
				continue
			}
			if v.Name.Space == plusNamespace && v.Name.Local == "Licensor" {
				licensorActive = true
				licensorDepth = depth
				licensorItemDepth = 0
				licensorSkip = 0
				licensorCurrent = &attributionLicensor{}
				captureLicensorAttrs(v.Attr)
				continue
			}
			if kind := xmpPropertyKind(v.Name); kind != "" {
				property = kind
				propertyAt = depth
				propertySkip = 0
				liAt = 0
				listItems = nil
				liText.Reset()
				directText.Reset()
				for _, attr := range v.Attr {
					if attr.Name.Space == rdfNamespace && attr.Name.Local == "resource" {
						directText.WriteString(attr.Value)
					}
				}
				continue
			}
			if v.Name.Space == rdfNamespace && v.Name.Local == "Description" {
				var descLicensor *attributionLicensor
				for _, attr := range v.Attr {
					switch {
					case attr.Name.Space == dcNamespace && attr.Name.Local == "creator":
						if len(attrAuthors) < maxAttributionAuthors {
							attrAuthors = append(attrAuthors, attr.Value)
						}
					case attr.Name.Space == dcNamespace && attr.Name.Local == "rights":
						if attrRights == "" {
							attrRights = attr.Value
						}
					case attr.Name.Space == photoshopNamespace && attr.Name.Local == "Credit":
						if attrCredit == "" {
							attrCredit = attr.Value
						}
					case attr.Name.Space == xmpRightsNamespace && attr.Name.Local == "WebStatement":
						if attrStatement == "" {
							attrStatement = attr.Value
						}
					case attr.Name.Space == iptcExtNamespace && attr.Name.Local == "DigitalSourceType":
						if attrSource == "" {
							attrSource = attr.Value
						}
					case attr.Name.Space == plusNamespace && attr.Name.Local == "LicensorName":
						if descLicensor == nil {
							descLicensor = &attributionLicensor{}
						}
						descLicensor.Name = attr.Value
					case attr.Name.Space == plusNamespace && attr.Name.Local == "LicensorURL":
						if descLicensor == nil {
							descLicensor = &attributionLicensor{}
						}
						descLicensor.URL = attr.Value
					}
				}
				if descLicensor != nil {
					out.Licensors = appendUniqueLicensors(out.Licensors, *descLicensor)
				}
			}
		case xml.CharData:
			if licensorActive {
				if licensorSkip == 0 && licensorField != "" {
					licensorFieldText.Write(v)
				}
				continue
			}
			if property != "" {
				if propertySkip > 0 {
					continue
				}
				if liAt > 0 {
					liText.Write(v)
				} else {
					directText.Write(v)
				}
			}
		case xml.EndElement:
			if licensorActive {
				if licensorSkip > 0 {
					if depth == licensorSkip {
						licensorSkip = 0
					}
					depth--
					continue
				}
				if licensorField != "" && depth == licensorFieldAt {
					value := strings.TrimSpace(licensorFieldText.String())
					if value == "" {
						value = licensorFieldRes
					}
					if licensorCurrent == nil {
						licensorCurrent = &attributionLicensor{}
					}
					switch licensorField {
					case "LicensorName":
						licensorCurrent.Name = value
					case "LicensorURL":
						licensorCurrent.URL = value
					}
					licensorField = ""
					licensorFieldAt = 0
					licensorFieldRes = ""
					licensorFieldText.Reset()
				}
				if licensorItemDepth > 0 && depth == licensorItemDepth {
					flushLicensor()
					licensorItemDepth = 0
				}
				if depth == licensorDepth {
					flushLicensor()
					licensorActive = false
					licensorDepth = 0
					licensorItemDepth = 0
					licensorSkip = 0
				}
				depth--
				continue
			}
			if property != "" {
				if propertySkip > 0 {
					if depth == propertySkip {
						propertySkip = 0
					}
					depth--
					continue
				}
				if liAt > 0 && depth == liAt {
					listItems = append(listItems, xmpListItem{
						lang: liLang,
						text: strings.TrimSpace(liText.String()),
					})
					liAt = 0
					liText.Reset()
				}
				if depth == propertyAt {
					finish()
				}
			}
			depth--
		}
	}
	if len(out.Authors) == 0 {
		out.Authors = append(out.Authors, attrAuthors...)
	}
	if out.Copyright == "" {
		out.Copyright = attrRights
	}
	if out.Credit == "" {
		out.Credit = attrCredit
	}
	if out.WebStatement == "" {
		out.WebStatement = sanitizeAttributionURL(attrStatement)
	}
	if out.DigitalSourceType == "" {
		out.DigitalSourceType = sanitizeDigitalSourceType(attrSource)
	}
	return out
}

func isXMLLang(name xml.Name) bool {
	return name.Local == "lang" && (name.Space == xmlNamespace || name.Space == "xml")
}

func xmpPropertyKind(name xml.Name) string {
	switch name.Space {
	case dcNamespace:
		switch name.Local {
		case "creator":
			return "authors"
		case "rights":
			return "rights"
		}
	case photoshopNamespace:
		if name.Local == "Credit" {
			return "credit"
		}
	case xmpRightsNamespace:
		if name.Local == "WebStatement" {
			return "webStatement"
		}
	case iptcExtNamespace:
		if name.Local == "DigitalSourceType" {
			return "digitalSourceType"
		}
	}
	return ""
}

func xmpRightsValue(items []xmpListItem) string {
	for _, item := range items {
		if item.text != "" && strings.EqualFold(item.lang, "x-default") {
			return item.text
		}
	}
	for _, item := range items {
		if item.text != "" {
			return item.text
		}
	}
	return ""
}

// removeAttributionFields drops every metadata field derived from EXIF, IPTC
// or XMP, so libvips cannot write a source tag back while rebuilding a block.
// Gain map, ICC and animation fields are deliberately left alone.
func removeAttributionFields(img *vips.Image) {
	for _, field := range img.GetFields() {
		switch {
		case field == "exif-data", field == "xmp-data", field == "iptc-data",
			field == "ipct-data", field == "photoshop-data", field == "image-description",
			field == "jpeg-thumbnail-data", field == "orientation", field == "xml":
			img.RemoveField(field)
		case strings.HasPrefix(field, "exif-"),
			strings.HasPrefix(field, "iptc-"),
			strings.HasPrefix(field, "xmp-"):
			img.RemoveField(field)
		}
	}
	// A lazy loader exposes the legacy misspelt field outside GetFields; the
	// first removal can reveal it, so remove it once more.
	img.RemoveField("ipct-data")
}

// applyAttributionMetadata replaces the image's metadata with the whitelist
// and returns the libvips keep mask for the export. It runs for every export
// attempt: libvips re-reads a lazy source's metadata while evaluating pixels,
// so a retry may see the source fields again.
func applyAttributionMetadata(img *vips.Image, a attribution) vips.Keep {
	removeAttributionFields(img)
	var keep vips.Keep
	if exif := buildAttributionExif(a); len(exif) > 0 {
		img.SetBlob("exif-data", exif)
		keep |= vips.KeepExif
	}
	if xmp := buildAttributionXmp(a); len(xmp) > 0 {
		img.SetBlob("xmp-data", xmp)
		keep |= vips.KeepXmp
	}
	if iptc := buildAttributionIptc(a); len(iptc) > 0 {
		img.SetBlob("iptc-data", iptc)
		keep |= vips.KeepIptc
	}
	return keep
}

func buildAttributionExif(a attribution) []byte {
	type field struct {
		tag   uint16
		value []byte
	}
	var fields []field
	if artist := limitAttributionText(strings.Join(a.Authors, "; ")); artist != "" {
		fields = append(fields, field{exifTagArtist, append([]byte(artist), 0)})
	}
	if copyright := limitAttributionText(a.Copyright); copyright != "" {
		fields = append(fields, field{exifTagCopyright, append([]byte(copyright), 0)})
	}
	if len(fields) == 0 {
		return nil
	}
	sort.Slice(fields, func(i, j int) bool { return fields[i].tag < fields[j].tag })

	ifdSize := 2 + 12*len(fields) + 4
	dataOffset := 8 + ifdSize
	data := make([]byte, 0, 2*maxAttributionFieldBytes)
	offsets := make([]uint32, len(fields))
	for i, f := range fields {
		offsets[i] = uint32(dataOffset + len(data))
		data = append(data, f.value...)
		if len(data)%2 == 1 {
			data = append(data, 0)
		}
	}
	out := make([]byte, 0, dataOffset+len(data))
	out = append(out, 'I', 'I')
	out = binary.LittleEndian.AppendUint16(out, 42)
	out = binary.LittleEndian.AppendUint32(out, 8)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(fields)))
	for i, f := range fields {
		out = binary.LittleEndian.AppendUint16(out, f.tag)
		out = binary.LittleEndian.AppendUint16(out, 2) // ASCII
		out = binary.LittleEndian.AppendUint32(out, uint32(len(f.value)))
		out = binary.LittleEndian.AppendUint32(out, offsets[i])
	}
	out = binary.LittleEndian.AppendUint32(out, 0) // no next IFD: no thumbnail
	return append(out, data...)
}

func buildAttributionXmp(a attribution) []byte {
	licensors := appendUniqueLicensors(nil, a.Licensors...)
	webStatement := sanitizeAttributionURL(a.WebStatement)
	digitalSourceType := sanitizeDigitalSourceType(a.DigitalSourceType)
	if len(a.Authors) == 0 && a.Credit == "" && a.Copyright == "" &&
		len(licensors) == 0 && webStatement == "" && digitalSourceType == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("<?xpacket begin=\"\uFEFF\" id=\"W5M0MpCehiHzreSzNTczkc9d\"?>")
	b.WriteString("<x:xmpmeta xmlns:x=\"adobe:ns:meta/\">")
	b.WriteString("<rdf:RDF xmlns:rdf=\"" + rdfNamespace + "\">")
	b.WriteString("<rdf:Description rdf:about=\"\"")
	if len(a.Authors) > 0 || a.Copyright != "" {
		b.WriteString(" xmlns:dc=\"" + dcNamespace + "\"")
	}
	if a.Credit != "" {
		b.WriteString(" xmlns:photoshop=\"" + photoshopNamespace + "\"")
	}
	if len(licensors) > 0 {
		b.WriteString(" xmlns:plus=\"" + plusNamespace + "\"")
	}
	if webStatement != "" {
		b.WriteString(" xmlns:xmpRights=\"" + xmpRightsNamespace + "\"")
	}
	if digitalSourceType != "" {
		b.WriteString(" xmlns:Iptc4xmpExt=\"" + iptcExtNamespace + "\"")
	}
	if webStatement != "" {
		b.WriteString(" xmpRights:WebStatement=\"")
		writeAttributionXMLText(&b, webStatement)
		b.WriteString("\"")
	}
	if digitalSourceType != "" {
		b.WriteString(" Iptc4xmpExt:DigitalSourceType=\"")
		writeAttributionXMLText(&b, digitalSourceType)
		b.WriteString("\"")
	}
	b.WriteString(">")
	if len(a.Authors) > 0 {
		b.WriteString("<dc:creator><rdf:Seq>")
		for _, author := range a.Authors {
			b.WriteString("<rdf:li>")
			writeAttributionXMLText(&b, author)
			b.WriteString("</rdf:li>")
		}
		b.WriteString("</rdf:Seq></dc:creator>")
	}
	if a.Copyright != "" {
		b.WriteString("<dc:rights><rdf:Alt><rdf:li xml:lang=\"x-default\">")
		writeAttributionXMLText(&b, a.Copyright)
		b.WriteString("</rdf:li></rdf:Alt></dc:rights>")
	}
	if a.Credit != "" {
		b.WriteString("<photoshop:Credit>")
		writeAttributionXMLText(&b, a.Credit)
		b.WriteString("</photoshop:Credit>")
	}
	if len(licensors) > 0 {
		b.WriteString("<plus:Licensor><rdf:Seq>")
		for _, licensor := range licensors {
			b.WriteString("<rdf:li rdf:parseType=\"Resource\">")
			if licensor.Name != "" {
				b.WriteString("<plus:LicensorName>")
				writeAttributionXMLText(&b, licensor.Name)
				b.WriteString("</plus:LicensorName>")
			}
			if licensor.URL != "" {
				b.WriteString("<plus:LicensorURL>")
				writeAttributionXMLText(&b, licensor.URL)
				b.WriteString("</plus:LicensorURL>")
			}
			b.WriteString("</rdf:li>")
		}
		b.WriteString("</rdf:Seq></plus:Licensor>")
	}
	b.WriteString("</rdf:Description></rdf:RDF></x:xmpmeta><?xpacket end=\"w\"?>")
	return []byte(b.String())
}

func writeAttributionXMLText(b *strings.Builder, value string) {
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r' || r >= 0x20:
			return r
		default:
			return -1
		}
	}, strings.ToValidUTF8(value, ""))
	_ = xml.EscapeText(b, []byte(value))
}

func buildAttributionIptc(a attribution) []byte {
	if len(a.Authors) == 0 && a.Credit == "" && a.Copyright == "" {
		return nil
	}
	var iim []byte
	iim = append(iim, iptcDataset(1, iptcTagCodedCharSet, []byte("\x1b%G"))...)
	for _, author := range a.Authors {
		iim = append(iim, iptcDataset(2, iptcTagByLine, []byte(author))...)
	}
	if a.Credit != "" {
		iim = append(iim, iptcDataset(2, iptcTagCredit, []byte(a.Credit))...)
	}
	if a.Copyright != "" {
		iim = append(iim, iptcDataset(2, iptcTagCopyright, []byte(a.Copyright))...)
	}
	out := make([]byte, 0, len(iim)+32)
	out = append(out, "Photoshop 3.0\x00"...)
	out = append(out, "8BIM"...)
	out = binary.BigEndian.AppendUint16(out, iptcPhotoshopIIM)
	out = append(out, 0, 0) // empty Pascal name, padded to an even length
	out = binary.BigEndian.AppendUint32(out, uint32(len(iim)))
	out = append(out, iim...)
	if len(iim)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

func iptcDataset(record, dataset byte, value []byte) []byte {
	// Every value is bounded by maxAttributionFieldBytes before it reaches
	// here, so the two-byte IIM length always fits.
	out := make([]byte, 0, len(value)+5)
	out = append(out, 0x1C, record, dataset)
	out = binary.BigEndian.AppendUint16(out, uint16(len(value)))
	return append(out, value...)
}
