package importer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Only these errors may cross the MCP boundary. Never forward extractor output,
// Location, policy text or a transport error: they can contain signed URLs.
type publicError string

func (e publicError) Error() string { return string(e) }

func Message(err error) string {
	reason, _ := errors.AsType[publicError](err)
	return string(reason)
}

func timeout(err error) bool {
	failure, ok := errors.AsType[net.Error](err)
	return ok && failure.Timeout()
}

// Use GET, not HEAD: sites often apply different status and framing rules.
// No environment proxy, cookies, connection reuse or cross-site Referer. The
// gateway checks every DNS answer and dials a numeric IP, including on redirects.
func (g gateway) pageClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: 64 << 10,
			DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, errPublic
				}
				n, err := strconv.ParseUint(port, 10, 16)
				if err != nil || n == 0 {
					return nil, errPublic
				}
				return g.connect(ctx, host, uint16(n))
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return publicError("The site redirected too many times.")
			}
			if req.URL.Scheme != "https" {
				return errHTTPS
			}
			if strings.ContainsAny(req.Response.Header.Get("Location"), "\\\r\n\t ") {
				return errPublic
			}
			if _, err := parseURL(req.URL.String()); err != nil {
				return err
			}
			// Validate the original hostname before net/http's IDNA conversion.
			if _, err := resolve(req.Context(), req.URL.Hostname(), g.dns); err != nil {
				return err
			}
			req.Header.Del("Referer")
			return nil
		},
	}
}

func (s Service) checkPage(ctx context.Context, source, parent *url.URL, knownPage bool) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		return "", errPublic
	}
	resp, err := s.pages.Do(req)
	if err != nil {
		if reason, ok := errors.AsType[publicError](err); ok {
			return "", reason
		}
		if timeout(err) {
			return "", publicError("The site timed out during the import check.")
		}
		return "", publicError("Could not reach the site over HTTPS. Check the URL and TLS certificate.")
	}
	resp.Body.Close()
	status := resp.StatusCode
	blocked := status == http.StatusUnauthorized || status == http.StatusForbidden
	if !blocked && (status < 200 || status >= 300) {
		return "", publicError(fmt.Sprintf("The site returned HTTP %d during the import check.", status))
	}
	// A failed extraction isn't evidence of a page. Only a verified access
	// challenge can extend the extractor's normal unsupported-page fallback.
	content := strings.ToLower(resp.Header.Get("Content-Type"))
	if mediaPath.MatchString(resp.Request.URL.Path) || strings.HasPrefix(content, "video/") || strings.HasPrefix(content, "audio/") {
		return "", errExtract
	}
	if parent != nil {
		if policy := framingRefusal(resp.Header, resp.Request.URL, parent); policy != "" {
			if blocked {
				policy = fmt.Sprintf("HTTP %d; %s", status, policy)
			}
			return "", publicError("Site refused embedding (" + policy + "). Use the site's embed URL.")
		}
	}
	if blocked {
		return fmt.Sprintf("Site blocked the import check (HTTP %d). Added as a web page.", status), nil
	}
	if !knownPage {
		return "", errExtract
	}
	return "", nil
}

// Enforced frame-ancestors supersedes X-Frame-Options. Each CSP policy must
// allow the parent; only the first instance of a directive in a policy counts.
func framingRefusal(headers http.Header, page, parent *url.URL) string {
	hasAncestors := false
	for _, field := range headers.Values("Content-Security-Policy") {
		for policy := range strings.SplitSeq(field, ",") {
			for directive := range strings.SplitSeq(policy, ";") {
				parts := strings.Fields(directive)
				if len(parts) == 0 || !strings.EqualFold(parts[0], "frame-ancestors") {
					continue
				}
				hasAncestors = true
				allowed := false
				for _, source := range parts[1:] {
					if allowsParent(strings.ToLower(source), page, parent) {
						allowed = true
						break
					}
				}
				if !allowed {
					return "CSP frame-ancestors"
				}
				break
			}
		}
	}
	if !hasAncestors {
		for _, field := range headers.Values("X-Frame-Options") {
			for option := range strings.SplitSeq(field, ",") {
				switch strings.ToUpper(strings.TrimSpace(option)) {
				case "DENY":
					return "X-Frame-Options: DENY"
				case "SAMEORIGIN":
					if !allowsParent("'self'", page, parent) {
						return "X-Frame-Options: SAMEORIGIN"
					}
				}
			}
		}
	}
	return ""
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// With no supplied origin, check for a generic cross-origin HTTPS frame.
func allowsParent(source string, page, parent *url.URL) bool {
	switch source {
	case "*", "http:":
		return true
	case "https:":
		return parent.Scheme != "http"
	case "'self'":
		return page.Scheme == parent.Scheme && strings.EqualFold(page.Hostname(), parent.Hostname()) && originPort(page) == originPort(parent)
	}
	if !strings.Contains(source, "://") {
		source = page.Scheme + "://" + source
	}
	source = strings.TrimSuffix(source, "/")
	anyPort := strings.HasSuffix(source, ":*")
	u, err := url.Parse(strings.TrimSuffix(source, ":*"))
	if err != nil || u.User != nil || u.Path != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	if parent.Host == "" {
		return u.Hostname() == "*" && anyPort
	}
	if u.Scheme == "https" && parent.Scheme != "https" {
		return false
	}
	// HTTP sources also allow HTTPS; an omitted port matches the parent's
	// default port after that upgrade.
	u.Scheme = parent.Scheme
	if !anyPort && originPort(u) != originPort(parent) {
		return false
	}
	host, want := strings.ToLower(parent.Hostname()), u.Hostname()
	return want == "*" || host == want || strings.HasPrefix(want, "*.") && strings.HasSuffix(host, want[1:])
}
