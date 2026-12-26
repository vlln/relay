// Command relay-tool-web provides `web_fetch` over Relay v3's Layer 1 `resident-jsonl`
// protocol using pure Go stdlib net/http with HTML-to-text extraction and zero internal imports.
package app

import (
	"context"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

func Main() {
	timeoutMs := flag.Int("timeout-ms", 20000, "default HTTP fetch timeout in milliseconds")
	allowPrivate := flag.Bool("allow-private", false, "allow fetching loopback/private/link-local addresses")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()

	if *listTools {
		toolhost.PrintTools(toolschema.Web())
		return
	}

	timeout := time.Duration(*timeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	envAllow := strings.TrimSpace(os.Getenv("RELAY_WEB_ALLOW_PRIVATE"))
	allowPriv := *allowPrivate || envAllow == "1" || strings.EqualFold(envAllow, "true")
	client := newHTTPClient(timeout, allowPriv)

	toolhost.Serve(true, func(ctx context.Context, name string, input map[string]any, _ func(string)) (string, bool) {
		if name != "web_fetch" {
			return fmt.Sprintf("unknown tool %q", name), true
		}
		return fetchURL(ctx, client, input)
	})
}

func fetchURL(ctx context.Context, client *http.Client, input map[string]any) (string, bool) {
	rawURL, _ := input["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Sprintf("invalid http/https url %q", rawURL), true
	}
	maxChars := 16000
	if v, ok := input["max_chars"].(float64); ok && int(v) > 0 {
		maxChars = int(v)
		if maxChars > 65536 {
			maxChars = 65536
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err.Error(), true
	}
	req.Header.Set("User-Agent", "relay-tool-web/3.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9,*/*;q=0.8")

	resp, err := client.Do(req)
	if err != nil {
		return err.Error(), true
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err.Error(), true
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errText := string(rawBody)
		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "html") {
			errText = htmlToText(errText)
		}
		errText = strings.TrimSpace(errText)
		errCap := min(maxChars, 2048)
		if len(errText) > errCap {
			cut := errCap
			for cut > 0 && !utf8.RuneStart(errText[cut]) {
				cut--
			}
			errText = errText[:cut] + " ... [truncated]"
		}
		return fmt.Sprintf("HTTP %d from %s: %s", resp.StatusCode, resp.Request.URL.String(), errText), true
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	text := string(rawBody)
	if strings.Contains(ct, "html") {
		text = htmlToText(text)
	}
	text = strings.TrimSpace(text)
	truncated := false
	if len(text) > maxChars {
		cut := maxChars
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
		truncated = true
	}
	var out strings.Builder
	fmt.Fprintf(&out, "[url: %s | status: %d]\n%s", resp.Request.URL.String(), resp.StatusCode, text)
	if truncated {
		fmt.Fprintf(&out, "\n[truncated at %d chars]", maxChars)
	}
	return out.String(), false
}

func htmlToText(src string) string {
	// Strip script/style/noscript blocks, then HTML tags, then normalize whitespace.
	lower := strings.ToLower(src)
	var clean strings.Builder
	i := 0
	for i < len(src) {
		skipTag := ""
		for _, tag := range []string{"<script", "<style", "<noscript"} {
			if strings.HasPrefix(lower[i:], tag) {
				skipTag = "</" + tag[1:] + ">"
				break
			}
		}
		if skipTag != "" {
			if end := strings.Index(lower[i:], skipTag); end >= 0 {
				i += end + len(skipTag)
				continue
			}
			break
		}
		if src[i] == '<' {
			if end := strings.IndexByte(src[i:], '>'); end >= 0 {
				tagBody := strings.ToLower(src[i+1 : i+end])
				if strings.HasPrefix(tagBody, "p") || strings.HasPrefix(tagBody, "/p") ||
					strings.HasPrefix(tagBody, "br") || strings.HasPrefix(tagBody, "div") ||
					strings.HasPrefix(tagBody, "li") || strings.HasPrefix(tagBody, "h") ||
					strings.HasPrefix(tagBody, "tr") {
					clean.WriteByte('\n')
				} else {
					clean.WriteByte(' ')
				}
				i += end + 1
				continue
			}
		}
		clean.WriteByte(src[i])
		i++
	}
	unescaped := html.UnescapeString(clean.String())
	lines := strings.Split(unescaped, "\n")
	var out []string
	for _, ln := range lines {
		ln = strings.Join(strings.Fields(ln), " ")
		if ln != "" {
			out = append(out, ln)
		}
	}
	return strings.Join(out, "\n")
}

func newHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	if allowPrivate {
		return &http.Client{Timeout: timeout}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for %q", host)
		}
		for _, ip := range ips {
			if isBlockedIP(ip.IP) {
				return nil, fmt.Errorf("blocked private/loopback/link-local address %s (%s)", ip.IP.String(), host)
			}
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}
