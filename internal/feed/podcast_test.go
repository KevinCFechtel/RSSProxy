package feed

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// These XML tags deliberately use Miniflux's exact namespace, independently of
// ITunesNS and gofeed's more permissive namespace matching.
type podcastRSS struct {
	Channel struct {
		Items []struct {
			GUID       guidElement `xml:"guid"`
			Published  string      `xml:"pubDate"`
			Duration   string      `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
			Enclosures []enclosure `xml:"enclosure"`
		} `xml:"item"`
	} `xml:"channel"`
}

type minifluxAttachment struct {
	URL      string `json:"url"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
}

// Run the real Miniflux RSS parser, not a local imitation of its attachment or
// duration logic. The CI adapter is pinned in .github/scripts/miniflux_compat.py.
func checkMiniflux(t *testing.T, body []byte, minutes int, want []minifluxAttachment) {
	t.Helper()
	t.Run("Miniflux", func(t *testing.T) {
		binary := os.Getenv("MINIFLUX_PARSER")
		if binary == "" {
			t.Skip("run python3 .github/scripts/miniflux_compat.py for real Miniflux parsing")
		}
		cmd := exec.Command(binary)
		cmd.Stdin = bytes.NewReader(body)
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("Miniflux parser: %v", err)
		}
		var entries []struct {
			ReadingTime    int                  `json:"reading_time"`
			Enclosures     []minifluxAttachment `json:"enclosures"`
			MediaPlayerURL string               `json:"media_player_url"`
			ImageURLs      []string             `json:"image_urls"`
		}
		if err := json.Unmarshal(data, &entries); err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("Miniflux entries: %s", data)
		}
		if entries[0].ReadingTime != minutes || !reflect.DeepEqual(entries[0].Enclosures, want) {
			t.Fatalf("Miniflux got %+v; want duration %d, attachments %+v", entries[0], minutes, want)
		}
		var playerURL string
		var images []string
		for _, attachment := range want {
			if strings.HasPrefix(attachment.MimeType, "image/") {
				images = append(images, attachment.URL)
			} else if playerURL == "" {
				playerURL = attachment.URL
			}
		}
		if entries[0].MediaPlayerURL != playerURL || !reflect.DeepEqual(entries[0].ImageURLs, images) {
			t.Fatalf("Miniflux media/image detection failed: %+v", entries[0])
		}
	})
}

func rssImageAttachments(doc *Document) int {
	count := 0
	for _, enclosure := range doc.Feed.Items[0].Enclosures {
		if strings.HasPrefix(enclosure.Type, "image/") {
			count++
		}
	}
	var visit func([]Element)
	visit = func(elements []Element) {
		for _, e := range elements {
			if e.Name.Space == MediaNS && imageElement(e) {
				count++
			}
			for _, part := range e.Parts {
				if part.Child != nil {
					visit([]Element{*part.Child})
				}
			}
		}
	}
	visit(doc.ItemExtras[0])
	return count
}

func renderPodcast(t *testing.T, c Config, doc *Document, ids map[string]Identity) []byte {
	t.Helper()
	before, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	body, err := Render(c, doc, ids)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Render(c, doc, ids)
	if err != nil || !bytes.Equal(body, again) {
		t.Fatal("RSS output is not deterministic")
	}
	after, err := json.Marshal(doc)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rendering mutated the source snapshot")
	}
	var strict podcastRSS
	if err := xml.Unmarshal(body, &strict); err != nil {
		t.Fatal(err)
	}
	if len(strict.Channel.Items) != 1 {
		t.Fatalf("unexpected RSS: %s", body)
	}
	item := strict.Channel.Items[0]
	if item.GUID.Value != ids["123"].GUID || item.GUID.IsPermalink != "false" ||
		item.Published != timeString(ids["123"].Published) {
		t.Fatalf("identity or publication date changed: %+v", item)
	}
	return body
}

var podcastAudio = minifluxAttachment{"https://example.org/episode.mp3", "audio/mpeg", 123456}

func TestITunesNamespaceAndMetadata(t *testing.T) {
	for _, ns := range []string{
		"http://www.itunes.com/DTDs/PodCast-1.0.dtd",
		"http://www.itunes.com/dtds/podcast-1.0.dtd",
		"HTTP://WWW.ITUNES.COM/DTDS/PODCAST-1.0.DTD",
	} {
		t.Run(ns, func(t *testing.T) {
			source := strings.ReplaceAll(podcastFixture, "http://www.itunes.com/DTDs/PodCast-1.0.dtd", ns)
			source = strings.Replace(source, "</item>", `<itunes:season>3</itunes:season>
<itunes:explicit>false</itunes:explicit><itunes:summary>Episode summary</itunes:summary>
<itunes:custom itunes:flag="yes"><itunes:child>Kept</itunes:child></itunes:custom></item>`, 1)
			c, doc, ids := fixture(t, source)
			// Remove artwork to isolate namespace/metadata preservation.
			c.Overrides.ItemImage.Mode = "remove"
			body := renderPodcast(t, c, doc, ids)
			var strict podcastRSS
			if err := xml.Unmarshal(body, &strict); err != nil {
				t.Fatal(err)
			}
			if strict.Channel.Items[0].Duration != "01:23:45" {
				t.Fatalf("Miniflux's case-sensitive namespace does not match: %s", body)
			}
			if ns != "http://www.itunes.com/dtds/podcast-1.0.dtd" && bytes.Contains(body, []byte(ns)) {
				t.Fatalf("non-canonical iTunes namespace remains in output: %s", body)
			}
			output, err := Parse(body)
			if err != nil {
				t.Fatal(err)
			}
			metadata := func(elements []Element) []byte {
				t.Helper()
				var itunes []Element
				for _, e := range elements {
					if e.Name.Space == ITunesNS {
						itunes = append(itunes, e)
					}
				}
				data, err := xml.Marshal(filterArtwork(itunes))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			if !bytes.Equal(metadata(doc.Extras), metadata(output.Extras)) ||
				!bytes.Equal(metadata(doc.ItemExtras[0]), metadata(output.ItemExtras[0])) {
				t.Fatalf("iTunes or other extension metadata changed: %s", body)
			}
			checkMiniflux(t, body, 83, []minifluxAttachment{podcastAudio})
		})
	}
}

func TestPodcastArtworkModes(t *testing.T) {
	artworks := []struct{ name, xml, url, mime string }{
		{"missing", "", "", ""},
		{"itunes", `<itunes:image href="https://example.org/art"/>`, "https://example.org/art", "image/*"},
		{"thumbnail", `<media:thumbnail url="https://example.org/old.jpg" width="300"/>`, "https://example.org/old.jpg", "image/jpeg"},
		{"content", `<media:content url="https://example.org/old.webp?x=1" medium="image" type="image/webp"/>`, "https://example.org/old.webp?x=1", "image/webp"},
		{"enclosure", `<enclosure url="https://example.org/old.png" type="image/png" length="321"/>`, "https://example.org/old.png", "image/png"},
		{"group", `<media:group><media:thumbnail url="https://example.org/old.jpg" width="300"/></media:group>`, "https://example.org/old.jpg", "image/jpeg"},
		{"relative-thumbnail", `<media:thumbnail url="images/old.jpg"/>`, "https://example.org/feeds/images/old.jpg", "image/jpeg"},
		{"relative-content", `<media:content url="images/old.jpg" medium="image" type="image/jpeg"/>`, "https://example.org/feeds/images/old.jpg", "image/jpeg"},
	}
	for _, artwork := range artworks {
		for _, mode := range []string{"", "original", "replace", "fallback", "remove"} {
			t.Run(artwork.name+"/"+mode, func(t *testing.T) {
				source := strings.Replace(podcastFixture,
					`<media:thumbnail url="https://example.org/old.jpg" width="300"/>`, artwork.xml, 1)
				c, doc, ids := fixture(t, source)
				c.URL = "https://example.org/feeds/rss"
				c.Overrides.ItemImage = Override{Mode: mode, Value: "https://cdn.example.org/new.png?cache=1"}
				body := renderPodcast(t, c, doc, ids)
				var strict podcastRSS
				if err := xml.Unmarshal(body, &strict); err != nil {
					t.Fatal(err)
				}
				// Audio remains the first enclosure, with every field unchanged.
				enclosures := strict.Channel.Items[0].Enclosures
				if len(enclosures) == 0 || enclosures[0] != (enclosure{podcastAudio.URL, podcastAudio.MimeType, "123456"}) {
					t.Fatalf("audio enclosure changed: %+v", enclosures)
				}
				want := []minifluxAttachment{podcastAudio}
				imageURL, imageMIME := artwork.url, artwork.mime
				if mode == "replace" || (mode == "fallback" && imageURL == "") {
					imageURL, imageMIME = c.Overrides.ItemImage.Value, "image/png"
				}
				if mode == "remove" {
					imageURL = ""
				}
				if imageURL != "" {
					size := int64(0)
					if artwork.name == "enclosure" && mode != "replace" {
						size = 321
					}
					want = append(want, minifluxAttachment{imageURL, imageMIME, size})
				}
				if bytes.Contains(body, []byte("<media:thumbnail")) {
					t.Fatalf("podcast thumbnail still precedes audio in Miniflux: %s", body)
				}
				output, err := Parse(body)
				if err != nil {
					t.Fatal(err)
				}
				if got := rssImageAttachments(output); got != len(want)-1 {
					t.Fatalf("image attachments=%d, want %d (no duplicates): %s", got, len(want)-1, body)
				}
				checkMiniflux(t, body, 83, want)
			})
		}
	}
}

func TestPodcastImageSources(t *testing.T) {
	source := strings.Replace(podcastFixture,
		`<media:thumbnail url="https://example.org/old.jpg" width="300"/>`,
		`<itunes:image href="https://example.org/itunes.jpg"/>
<media:thumbnail url="https://example.org/thumb.png"/>
<media:content url="https://example.org/content" medium="image" type="image/avif"/>
<enclosure url="https://example.org/enclosure.gif" type="image/gif" length="42"/>`, 1)
	for _, tt := range []struct{ source, url, mime string }{
		{"", "https://example.org/itunes.jpg", "image/jpeg"},
		{"auto", "https://example.org/itunes.jpg", "image/jpeg"},
		{"image", "https://example.org/itunes.jpg", "image/jpeg"},
		{"itunes:image", "https://example.org/itunes.jpg", "image/jpeg"},
		{"media:thumbnail", "https://example.org/thumb.png", "image/png"},
		{"media:content", "https://example.org/content", "image/avif"},
		{"enclosure", "https://example.org/enclosure.gif", "image/gif"},
	} {
		t.Run(tt.source, func(t *testing.T) {
			c, doc, ids := fixture(t, source)
			// Explicit source selection already filters extension artwork; remove
			// the unrelated image enclosure to isolate that existing behavior.
			doc.Feed.Items[0].Enclosures = doc.Feed.Items[0].Enclosures[1:]
			if tt.source == "enclosure" {
				c, doc, ids = fixture(t, source)
			}
			c.Overrides.ItemImageSource = tt.source
			body := renderPodcast(t, c, doc, ids)
			// auto/image preserve original metadata. Explicit namespace sources
			// emit the selected image, without losing its declared MIME type.
			if tt.source == "" || tt.source == "auto" {
				checkMiniflux(t, body, 83, []minifluxAttachment{
					podcastAudio,
					{"https://example.org/thumb.png", "image/png", 0},
					{"https://example.org/content", "image/avif", 0},
					{tt.url, tt.mime, 0},
				})
				return
			}
			size := int64(0)
			if tt.source == "enclosure" {
				size = 42
			}
			checkMiniflux(t, body, 83, []minifluxAttachment{
				podcastAudio, {tt.url, tt.mime, size},
			})
		})
	}
}

func TestPodcastArtworkMIMEAndMediaPreservation(t *testing.T) {
	for _, tt := range []struct{ url, mime string }{
		{"https://cdn.example.org/art.JPG?token=123", "image/jpeg"},
		{"https://cdn.example.org/art.webp#cover", "image/webp"},
		{"https://cdn.example.org/image?id=art.png", "image/*"},
		{"https://cdn.example.org/art", "image/*"},
	} {
		t.Run(tt.url, func(t *testing.T) {
			source := strings.Replace(podcastFixture, "</item>",
				`<enclosure url="https://example.org/episode.mp4" type="video/mp4" length="654321"/>
<media:group><media:content url="https://example.org/extra.mp3" type="audio/mpeg" fileSize="456"/>
<media:description>Media description</media:description></media:group></item>`, 1)
			c, doc, ids := fixture(t, source)
			c.Overrides.ItemImage = Override{Mode: "replace", Value: tt.url}
			body := renderPodcast(t, c, doc, ids)
			checkMiniflux(t, body, 83, []minifluxAttachment{
				podcastAudio,
				{"https://example.org/episode.mp4", "video/mp4", 654321},
				{tt.url, tt.mime, 0},
				{"https://example.org/extra.mp3", "audio/mpeg", 456},
			})
			if !bytes.Contains(body, []byte("Media description")) {
				t.Fatal("nested non-image media metadata lost")
			}
		})
	}
}

func TestPodcastNestedArtworkRemainsMediaMetadata(t *testing.T) {
	source := strings.Replace(podcastFixture,
		`<media:thumbnail url="https://example.org/old.jpg" width="300"/>`,
		`<media:content url="https://example.org/extra.mp3" type="audio/mpeg" fileSize="456">
<media:thumbnail url="https://example.org/cover.png" width="300"/>
</media:content>`, 1)
	c, doc, ids := fixture(t, source)
	body := renderPodcast(t, c, doc, ids)
	if !bytes.Contains(body, []byte(`<media:thumbnail url="https://example.org/cover.png" width="300"`)) {
		t.Fatal("nested audio metadata was changed")
	}
	checkMiniflux(t, body, 83, []minifluxAttachment{
		podcastAudio,
		{"https://example.org/extra.mp3", "audio/mpeg", 456},
		{"https://example.org/cover.png", "image/png", 0},
	})
}

func TestPodcastVideoWithoutDuration(t *testing.T) {
	source := strings.ReplaceAll(podcastFixture, "episode.mp3", "episode.mp4")
	source = strings.ReplaceAll(source, "audio/mpeg", "video/mp4")
	source = strings.Replace(source, "<itunes:duration>01:23:45</itunes:duration>", "", 1)
	c, doc, ids := fixture(t, source)
	c.Overrides.ItemImage = Override{Mode: "replace", Value: "https://example.org/new.png"}
	body := renderPodcast(t, c, doc, ids)
	checkMiniflux(t, body, 0, []minifluxAttachment{
		{"https://example.org/episode.mp4", "video/mp4", 123456},
		{"https://example.org/new.png", "image/png", 0},
	})
}

func TestPodcastStoredNamespaceSnapshot(t *testing.T) {
	for _, kind := range []string{"regular", "group"} {
		t.Run(kind, func(t *testing.T) {
			source := strings.Replace(podcastFixture,
				`<media:thumbnail url="https://example.org/old.jpg" width="300"/>`,
				`<itunes:image href="images/old.jpg"/>`, 1)
			c, doc, ids := fixture(t, source)
			c.URL = "https://example.org/feeds/rss"
			// Simulate a JSON snapshot saved by RSSProxy before the namespace fix.
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			data = bytes.ReplaceAll(data, []byte(ITunesNS), []byte("http://www.itunes.com/DTDs/PodCast-1.0.dtd"))
			if err := json.Unmarshal(data, doc); err != nil {
				t.Fatal(err)
			}
			if kind == "group" {
				c.Type = "group"
				doc, err = MergeGroup(c, []GroupSource{{URL: c.URL, Document: doc}})
				if err != nil {
					t.Fatal(err)
				}
				c.URL = ""
			}
			c.Overrides.ItemImageSource = "itunes:image"
			c.Overrides.ImageURL = Override{Mode: "replace", Value: "https://example.org/new.png"}
			body := renderPodcast(t, c, doc, ids)
			if bytes.Contains(body, []byte("old.png")) {
				t.Fatal("channel artwork override did not remove cached iTunes artwork")
			}
			checkMiniflux(t, body, 83, []minifluxAttachment{
				podcastAudio, {"https://example.org/feeds/images/old.jpg", "image/jpeg", 0},
			})
		})
	}
}

func TestNewsArtworkUnchanged(t *testing.T) {
	source := strings.Replace(podcastFixture,
		`<enclosure url="https://example.org/episode.mp3" type="audio/mpeg" length="123456"/>`, "", 1)
	source = strings.Replace(source, "<itunes:duration>01:23:45</itunes:duration>", "", 1)
	for _, mode := range []string{"original", "replace", "fallback", "remove"} {
		t.Run(mode, func(t *testing.T) {
			c, doc, ids := fixture(t, source)
			c.Overrides.ItemImage = Override{Mode: mode, Value: "https://example.org/new.png"}
			body := renderPodcast(t, c, doc, ids)
			want := []minifluxAttachment{}
			if mode != "remove" {
				imageURL := "https://example.org/old.jpg"
				if mode == "replace" {
					imageURL = c.Overrides.ItemImage.Value
				}
				if !bytes.Contains(body, []byte(`<media:thumbnail url="`+imageURL+`"`)) {
					t.Fatalf("news image representation changed: %s", body)
				}
				want = append(want, minifluxAttachment{imageURL, "image/*", 0})
			}
			checkMiniflux(t, body, 0, want)
		})
	}
}

func TestGroupArtworkPreservesIdentitiesAndSourceBases(t *testing.T) {
	source := strings.Replace(podcastFixture, "https://example.org/old.jpg", "images/old.jpg", 1)
	_, doc, ids := fixture(t, source)
	c := DefaultConfig()
	c.Type, c.Name, c.SourceIDs = "group", "Merged", []int64{1, 2}
	c.Identity = IdentityRule{Source: "guid", Kind: "regex", Regex: `-(?P<id>[0-9]+)\.html$`}
	merged, err := MergeGroup(c, []GroupSource{
		{URL: "https://example.org/feeds/", Document: doc},
		{URL: "https://other.example.org/", Document: doc},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"original", "replace", "fallback", "remove"} {
		t.Run(mode, func(t *testing.T) {
			c.Overrides.ItemImage = Override{Mode: mode, Value: "https://example.org/new.png"}
			body := renderPodcast(t, c, merged, ids)
			want := []minifluxAttachment{podcastAudio}
			if mode != "remove" {
				url, mime := "https://example.org/feeds/images/old.jpg", "image/jpeg"
				if mode == "replace" {
					url, mime = c.Overrides.ItemImage.Value, "image/png"
				}
				want = append(want, minifluxAttachment{url, mime, 0})
			}
			checkMiniflux(t, body, 83, want)
		})
	}
}

func TestGroupArtworkMixedNewsAndPodcasts(t *testing.T) {
	_, podcast, ids := fixture(t, podcastFixture)
	newsSource := strings.ReplaceAll(podcastFixture, "old-123.html", "news-456.html")
	newsSource = strings.Replace(newsSource,
		`<enclosure url="https://example.org/episode.mp3" type="audio/mpeg" length="123456"/>`, "", 1)
	_, news, _ := fixture(t, newsSource)
	c := DefaultConfig()
	c.Type, c.Name = "group", "Mixed"
	c.Identity = IdentityRule{Source: "guid", Kind: "regex", Regex: `-(?P<id>[0-9]+)\.html$`}
	merged, err := MergeGroup(c, []GroupSource{
		{URL: "https://example.org/rss", Document: podcast},
		{URL: "https://news.example.org/rss", Document: news},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids["456"] = Identity{GUID: "urn:uuid:news-456", Published: ids["123"].Published}
	c.Overrides.ItemImage = Override{Mode: "replace", Value: "https://example.org/new.png"}
	body, err := Render(c, merged, ids)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(body)
	if err != nil || len(parsed.Feed.Items) != 2 {
		t.Fatalf("invalid mixed group: %v", err)
	}
	for i, want := range []struct{ key, element string }{{"123", "content"}, {"456", "thumbnail"}} {
		if parsed.Feed.Items[i].GUID != ids[want.key].GUID ||
			parsed.Feed.Items[i].PublishedParsed == nil ||
			!parsed.Feed.Items[i].PublishedParsed.Equal(*ids[want.key].Published) ||
			!hasElement(parsed.ItemExtras[i], MediaNS, want.element) {
			t.Fatalf("mixed group changed identities or news/podcast image handling: %s", body)
		}
	}
}
