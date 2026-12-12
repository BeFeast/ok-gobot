package tools

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// WebFetchTool fetches and extracts content from URLs
type WebFetchTool struct {
	userAgent string
}

// NewWebFetchTool creates a new web fetch tool
func NewWebFetchTool() *WebFetchTool {
	return &WebFetchTool{
		userAgent: "Mozilla/5.0 (compatible; OKGoBot/1.0)",
	}
}

// buildClient returns an http.Client that enforces SSRF checks at the
// transport layer (via SSRFSafeTransport) and, when a network policy is
// present in ctx, also validates redirects against the allowlist — returning
// *ToolDenial for consistency with the guard layer.
//
// The transport-layer enforcement eliminates the DNS-rebinding TOCTOU window
// by checking resolved IPs immediately before dialing, rather than relying
// solely on a pre-flight DNS lookup.
func (w *WebFetchTool) buildClient(ctx context.Context) *http.Client {
	policy := NetworkPolicyFromContext(ctx)
	allowInternal := policy != nil && policy.AllowInternalNetworks
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: SSRFSafeTransport(allowInternal),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if denial := checkNetworkTarget(req.Context(), "web_fetch", req.URL.String(), policy); denial != nil {
				return denial
			}
			return nil
		},
	}
}

func (w *WebFetchTool) Name() string {
	return "web_fetch"
}

func (w *WebFetchTool) Description() string {
	return "Fetch and extract content from a URL"
}

func (w *WebFetchTool) Execute(ctx context.Context, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("usage: web_fetch <url>")
	}

	urlStr := args[0]
	policy := NetworkPolicyFromContext(ctx)

	if denial := checkNetworkTarget(ctx, "web_fetch", urlStr, policy); denial != nil {
		return "", denial
	}

	req, err := http.NewRequestWithContext(ctx, "GET", urlStr, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	if cache, ok := ctx.Value(webFetchRunCacheKey{}).(*webFetchRunCache); ok {
		key := webFetchCacheKey{url: normalizedWebFetchURL(*req.URL), policy: policy, userAgent: w.userAgent}
		return cache.fetch(ctx, key, func() (string, error) {
			return w.fetch(req, urlStr)
		})
	}
	return w.fetch(req, urlStr)
}

func normalizedWebFetchURL(u url.URL) string {
	u.Host = strings.ToLower(u.Host)
	switch u.Scheme {
	case "http":
		u.Host = strings.TrimSuffix(u.Host, ":80")
	case "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}
	if u.Path == "" {
		u.Path = "/"
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

func (w *WebFetchTool) fetch(req *http.Request, urlStr string) (string, error) {
	client := w.buildClient(req.Context())
	req.Header.Set("User-Agent", w.userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	resp, err := client.Do(req)
	if err != nil {
		// Unwrap ToolDenial from redirect checks so callers see the correct type.
		if denial, ok := IsToolDenial(err); ok {
			return "", denial
		}
		return "", fmt.Errorf("failed to fetch URL: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	// Read body with limit
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024)) // 1MB limit
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}

	// Try readability extraction first
	article, err := ExtractArticle(string(body), urlStr)
	var content, title string
	var metadata strings.Builder

	if err == nil && article.Length > 100 {
		// Readability succeeded with meaningful content
		title = article.Title
		content = article.Content

		// Add metadata if available
		if article.Byline != "" {
			metadata.WriteString(fmt.Sprintf("Author: %s\n", article.Byline))
		}
		if article.SiteName != "" {
			metadata.WriteString(fmt.Sprintf("Site: %s\n", article.SiteName))
		}
		if article.Excerpt != "" {
			metadata.WriteString(fmt.Sprintf("Excerpt: %s\n", article.Excerpt))
		}
	} else {
		// Fall back to basic extraction
		content, title = w.extractContent(string(body))
	}

	// Format result
	result := fmt.Sprintf("**%s**\n\nURL: %s\n%s\n%s", title, urlStr, metadata.String(), content)

	// Truncate if too long (increased from 8KB to 12KB)
	if len(result) > 12000 {
		result = result[:12000] + "\n\n... (truncated)"
	}

	return result, nil
}

func validateURL(rawURL string) error {
	if denial := CheckNetworkTarget("web_fetch", rawURL, nil); denial != nil {
		return denial
	}
	return nil
}

// extractContent extracts main content from HTML
func (w *WebFetchTool) extractContent(htmlStr string) (string, string) {
	doc, err := html.Parse(strings.NewReader(htmlStr))
	if err != nil {
		return w.fallbackExtract(htmlStr), ""
	}

	var title string
	var content strings.Builder

	var extractText func(*html.Node)
	extractText = func(n *html.Node) {
		if n.Type == html.ElementNode {
			// Skip script, style, nav, header, footer
			switch n.Data {
			case "script", "style", "nav", "header", "footer", "aside", "noscript":
				return
			case "title":
				if n.FirstChild != nil {
					title = n.FirstChild.Data
				}
				return
			}
		}

		if n.Type == html.TextNode {
			text := strings.TrimSpace(n.Data)
			if text != "" {
				content.WriteString(text)
				content.WriteString(" ")
			}
		}

		// Add newlines after block elements
		if n.Type == html.ElementNode {
			switch n.Data {
			case "p", "div", "br", "h1", "h2", "h3", "h4", "h5", "h6", "li":
				content.WriteString("\n")
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			extractText(c)
		}

		// Add newlines after closing block elements
		if n.Type == html.ElementNode {
			switch n.Data {
			case "p", "div", "h1", "h2", "h3", "h4", "h5", "h6":
				content.WriteString("\n")
			}
		}
	}

	extractText(doc)

	// Clean up the content
	text := content.String()
	text = w.cleanText(text)

	return text, title
}

// fallbackExtract uses regex to extract text when HTML parsing fails
func (w *WebFetchTool) fallbackExtract(htmlStr string) string {
	// Remove script and style tags
	scriptRe := regexp.MustCompile(`(?is)<script.*?</script>`)
	htmlStr = scriptRe.ReplaceAllString(htmlStr, "")

	styleRe := regexp.MustCompile(`(?is)<style.*?</style>`)
	htmlStr = styleRe.ReplaceAllString(htmlStr, "")

	// Remove all HTML tags
	tagRe := regexp.MustCompile(`<[^>]+>`)
	text := tagRe.ReplaceAllString(htmlStr, " ")

	return w.cleanText(text)
}

// cleanText normalizes whitespace and removes excessive newlines
func (w *WebFetchTool) cleanText(text string) string {
	// Replace multiple spaces with single space
	spaceRe := regexp.MustCompile(`[ \t]+`)
	text = spaceRe.ReplaceAllString(text, " ")

	// Replace multiple newlines with double newline
	newlineRe := regexp.MustCompile(`\n{3,}`)
	text = newlineRe.ReplaceAllString(text, "\n\n")

	// Trim each line
	lines := strings.Split(text, "\n")
	var cleaned []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}

	return strings.Join(cleaned, "\n")
}

// GetSchema and ExecuteJSON (tool-schema disease, fixed fleet-wide 2026-08-21).
func (w *WebFetchTool) GetSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"url": map[string]interface{}{
				"type":        "string",
				"description": "HTTP(S) URL to fetch",
			},
		},
		"required": []string{"url"},
	}
}

func (w *WebFetchTool) ExecuteJSON(ctx context.Context, params map[string]string) (string, error) {
	u := firstNonEmpty(params["url"], params["link"], params["input"])
	if u == "" {
		return "", fmt.Errorf("web_fetch: 'url' is required")
	}
	return w.Execute(ctx, u)
}
