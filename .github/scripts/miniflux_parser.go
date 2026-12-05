// Test-only adapter, built inside the pinned Miniflux checkout by miniflux_compat.py.
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/rss"
)

type parsedEntry struct {
	ReadingTime    int                 `json:"reading_time"`
	Enclosures     model.EnclosureList `json:"enclosures"`
	MediaPlayerURL string              `json:"media_player_url"`
	ImageURLs      []string            `json:"image_urls"`
}

func main() {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	feed, err := rss.Parse("https://proxy.example.org/feed", bytes.NewReader(data))
	if err != nil {
		panic(err)
	}
	entries := make([]parsedEntry, 0, len(feed.Entries))
	for _, entry := range feed.Entries {
		result := parsedEntry{ReadingTime: entry.ReadingTime, Enclosures: entry.Enclosures}
		if player := entry.Enclosures.FindMediaPlayerEnclosure(); player != nil {
			result.MediaPlayerURL = player.URL
		}
		for _, enclosure := range entry.Enclosures {
			if enclosure.IsImage() {
				result.ImageURLs = append(result.ImageURLs, enclosure.URL)
			}
		}
		entries = append(entries, result)
	}
	if err := json.NewEncoder(os.Stdout).Encode(entries); err != nil {
		panic(err)
	}
}
