package settings

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

const maxDashboardLinkRunes = 512

// ErrInvalidDashboardURL marks permanent configuration input that cannot be
// repaired by retrying the same claimed digest period.
var ErrInvalidDashboardURL = errors.New("invalid dashboard URL")

// DashboardLink returns the generated dashboard route for a safe configured center URL.
func DashboardLink(baseURL string) (string, error) {
	return safeDashboardLink(baseURL)
}

// IsDashboardLinkFor reports whether link is the generated dashboard route for baseURL.
func IsDashboardLinkFor(baseURL, link string) bool {
	expected, err := safeDashboardLink(baseURL)
	return err == nil && expected == link
}

func safeDashboardLink(raw string) (string, error) {
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("%w: contains surrounding whitespace", ErrInvalidDashboardURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", ErrInvalidDashboardURL
	}
	if !safeDashboardAuthority(u) || !safeDashboardLocation(u, raw) {
		return "", fmt.Errorf("%w: must be an absolute HTTP(S) base URL without credentials, query, or fragment", ErrInvalidDashboardURL)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "" {
		u.Path = "/"
	} else {
		u.Path += "/"
	}
	u.RawPath = ""
	u.Fragment = "/"
	link := u.String()
	if utf8.RuneCountInString(link) > maxDashboardLinkRunes {
		return "", fmt.Errorf("%w: exceeds the %d-character dashboard link limit", ErrInvalidDashboardURL, maxDashboardLinkRunes)
	}
	return link, nil
}

func safeDashboardAuthority(u *url.URL) bool {
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "https" || scheme == "http") && u.Hostname() != "" && u.User == nil && u.Opaque == ""
}

func safeDashboardLocation(u *url.URL, raw string) bool {
	return u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(raw, "#")
}
