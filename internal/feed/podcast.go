package feed

import (
	"encoding/xml"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/mmcdole/gofeed"
)

func podcastImage(value, mediaType string) Element {
	e := artwork(MediaNS, "content", value)
	e.Attrs = append(e.Attrs, xml.Attr{Name: xml.Name{Local: "medium"}, Value: "image"})
	if mediaType != "" {
		e.Attrs = append(e.Attrs, xml.Attr{Name: xml.Name{Local: "type"}, Value: mediaType})
	}
	return e
}

// Miniflux processes thumbnails before RSS enclosures regardless of XML order,
// but media:content after them. Only episodes with audio/video enclosures take
// this path; ordinary news feeds keep their existing representation.
func preparePodcastArtwork(item *rssItem, base string) {
	sort.SliceStable(item.Enclosures, func(i, j int) bool {
		return !strings.HasPrefix(item.Enclosures[i].Type, "image/") &&
			strings.HasPrefix(item.Enclosures[j].Type, "image/")
	})
	var convert func([]Element) []Element
	convert = func(elements []Element) []Element {
		result := make([]Element, 0, len(elements))
		for _, e := range elements {
			if e.Name.Space == MediaNS && e.Name.Local == "thumbnail" {
				converted := podcastImage(resolve(base, e.Attr("url")), podcastImageType(base, e.Attr("url"), nil, []Element{e}))
				// Retain dimensions and other source metadata, not pixel counts
				// masquerading as enclosure byte lengths.
				for _, attr := range e.Attrs {
					if attr.Name.Space != "" || (attr.Name.Local != "url" && attr.Name.Local != "medium" && attr.Name.Local != "type") {
						converted.Attrs = append(converted.Attrs, attr)
					}
				}
				e.Name, e.Attrs = converted.Name, converted.Attrs
			} else if e.Name.Space == MediaNS && imageElement(e) {
				// Miniflux resolves attachments against the website URL, which
				// may differ from the source feed's directory.
				e.Attrs = append([]xml.Attr(nil), e.Attrs...)
				for i := range e.Attrs {
					if e.Attrs[i].Name.Space == "" && e.Attrs[i].Name.Local == "url" {
						e.Attrs[i].Value = resolve(base, e.Attrs[i].Value)
					}
				}
			}
			// A thumbnail inside audio/video media:content is metadata of that
			// content, not a standalone attachment. Leave it intact.
			if e.Name.Space == MediaNS && e.Name.Local == "group" {
				parts := make([]Part, len(e.Parts))
				for i, part := range e.Parts {
					if part.Child != nil {
						child := convert([]Element{*part.Child})[0]
						part.Child = &child
					}
					parts[i] = part
				}
				e.Parts = parts
			}
			result = append(result, e)
		}
		return result
	}
	item.Extras = convert(item.Extras)
}

func hasPodcastImage(item rssItem, base, value string) bool {
	for _, e := range item.Enclosures {
		if strings.HasPrefix(e.Type, "image/") && e.URL == value {
			return true
		}
	}
	matches := func(e Element) bool {
		return e.Name.Space == MediaNS && imageElement(e) && resolve(base, e.Attr("url")) == value
	}
	// Miniflux recognizes only item-level and direct media:group attachments,
	// not iTunes artwork or thumbnails nested inside media:content.
	for _, e := range item.Extras {
		if matches(e) {
			return true
		}
		if e.Name.Space == MediaNS && e.Name.Local == "group" {
			for _, part := range e.Parts {
				if part.Child != nil && matches(*part.Child) {
					return true
				}
			}
		}
	}
	return false
}

// Prefer a declared image MIME type for this exact URL. For configured URLs,
// only recognize common image suffixes in the URL path (not query parameters).
// Unknown formats omit type; medium="image" still identifies an image attachment.
// Never fetch an image or use the host's variable MIME database.
func podcastImageType(base, value string, enclosures []*gofeed.Enclosure, extras []Element) string {
	value = resolve(base, value)
	for _, e := range enclosures {
		if e != nil && resolve(base, e.URL) == value && strings.HasPrefix(e.Type, "image/") {
			return e.Type
		}
	}
	var declaredType func([]Element) string
	declaredType = func(elements []Element) string {
		for _, e := range elements {
			if imageElement(e) && resolve(base, e.Attr("url")) == value && strings.HasPrefix(e.Attr("type"), "image/") {
				return e.Attr("type")
			}
			for _, part := range e.Parts {
				if part.Child != nil {
					if mediaType := declaredType([]Element{*part.Child}); mediaType != "" {
						return mediaType
					}
				}
			}
		}
		return ""
	}
	if mediaType := declaredType(extras); mediaType != "" {
		return mediaType
	}
	u, err := url.Parse(value)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".avif":
		return "image/avif"
	case ".svg":
		return "image/svg+xml"
	}
	return ""
}
