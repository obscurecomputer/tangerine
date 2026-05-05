package m3u

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"obscure.computer/tangerine/store"
)

type Parser struct {
	url    string
	client *http.Client
}

func NewParser(url string) *Parser {
	return &Parser{
		url:    url,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// RefreshChannels fetches the M3U, parses it, and upserts channels into the store.
func (p *Parser) RefreshChannels(s *store.Store) error {
	channels, err := p.Fetch()
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	if err := s.UpsertChannels(channels); err != nil {
		return fmt.Errorf("upsert: %w", err)
	}
	return nil
}

func (p *Parser) Fetch() ([]store.Channel, error) {
	resp, err := p.client.Get(p.url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	return parse(resp.Body)
}

// parse reads an M3U playlist and returns channels.
// Handles both #EXTINF directives and raw URLs.
func parse(r io.Reader) ([]store.Channel, error) {
	scanner := bufio.NewScanner(r)

	var channels []store.Channel
	var current store.Channel

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line == "#EXTM3U" {
			continue
		}

		if strings.HasPrefix(line, "#EXTINF") {
			current = parseExtinf(line)
			continue
		}

		if strings.HasPrefix(line, "#") {
			continue
		}

		// This is a URL line
		if line != "" {
			current.URL = line
			if current.Name == "" {
				current.Name = line
			}
			channels = append(channels, current)
			current = store.Channel{}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return channels, nil
}

// parseExtinf extracts name, logo, and group from an #EXTINF line.
// Example: #EXTINF:-1 tvg-id="ABC7.us" tvg-logo="https://..." group-title="US",ABC7
func parseExtinf(line string) store.Channel {
	var ch store.Channel

	// Name is after the last comma
	if idx := strings.LastIndex(line, ","); idx != -1 {
		ch.Name = strings.TrimSpace(line[idx+1:])
	}

	ch.Logo = extractAttr(line, "tvg-logo")
	ch.GroupTitle = extractAttr(line, "group-title")

	return ch
}

func extractAttr(line, attr string) string {
	prefix := attr + `="`
	idx := strings.Index(line, prefix)
	if idx == -1 {
		return ""
	}
	rest := line[idx+len(prefix):]
	end := strings.Index(rest, `"`)
	if end == -1 {
		return ""
	}
	return rest[:end]
}
