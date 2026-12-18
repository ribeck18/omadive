package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// Streams name the upstream provider by its display name ("Amazon Bedrock"),
// while provider.order takes slugs ("amazon-bedrock"). Most slugs are the
// name in kebab case, but not all ("Moonshot AI" is "moonshotai"), so the
// list from GET /providers is consulted once.

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(name string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
}

// ProviderSlug returns the OpenRouter slug for a provider's display name.
func (c *Client) ProviderSlug(ctx context.Context, name string) string {
	if name == "" {
		return ""
	}
	c.mu.Lock()
	slugs := c.slugs
	c.mu.Unlock()
	if slugs == nil {
		slugs = c.fetchSlugs(ctx)
	}
	if s, ok := slugs[strings.ToLower(name)]; ok {
		return s
	}
	return slugify(name)
}

func (c *Client) fetchSlugs(ctx context.Context) map[string]string {
	req, err := c.newRequest(ctx, http.MethodGet, "/providers", nil)
	if err != nil {
		return nil
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Data []struct {
			Name string `json:"name"`
			Slug string `json:"slug"`
		} `json:"data"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil || len(body.Data) == 0 {
		return nil
	}
	m := make(map[string]string, len(body.Data))
	for _, p := range body.Data {
		m[strings.ToLower(p.Name)] = p.Slug
	}
	c.mu.Lock()
	c.slugs = m
	c.mu.Unlock()
	return m
}
