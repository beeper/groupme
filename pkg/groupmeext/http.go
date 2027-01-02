package groupmeext

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.mau.fi/util/shape"
	"golang.org/x/net/publicsuffix"
)

func formatJSONShape(raw []byte, maxDepth int) string {
	return cmp.Or(strings.Join(shape.JSON(raw, maxDepth), ","), "empty")
}

// GroupMe documents a 50 MB limit for document sharing.
const MaxMediaSize = 50_000_000

// GroupMe web accepts file attachments up to 1 GiB.
const MaxFileSize = 1 << 30

var mediaHTTPClient = newMediaHTTPClient(validateMediaURL)
var imageHTTPClient = newMediaHTTPClient(validateImageURL)
var mediaStreamHTTPClient = newMediaStreamHTTPClient(validateMediaURL)
var imageStreamHTTPClient = newMediaStreamHTTPClient(validateImageURL)

func newMediaHTTPClient(validate func(*url.URL) error) *http.Client {
	return &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many media redirects")
			}
			if err := validate(req.URL); err != nil {
				return err
			}
			if req.URL.Host != via[0].URL.Host {
				req.Header.Del("X-Access-Token")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
}

func newMediaStreamHTTPClient(validate func(*url.URL) error) *http.Client {
	client := newMediaHTTPClient(validate)
	client.Timeout = 0
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = time.Minute
	client.Transport = transport
	return client
}

var giphyImageHost = regexp.MustCompile(`^(media[0-9]*|i)\.giphy\.com$`)

func IsGiphyImageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Port() == "" &&
		giphyImageHost.MatchString(u.Hostname()) && strings.HasSuffix(u.Path, ".gif")
}

var giphyEncodedParams = regexp.MustCompile(`^/media/v1\.([^/]+)`)

// IsStickerURL matches what GroupMe web renders as a sticker: Tenor, or GIPHY with ct=s.
func IsStickerURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	} else if u.Hostname() == "media.tenor.com" {
		return true
	} else if !IsGiphyImageURL(rawURL) {
		return false
	} else if u.Query().Get("ct") == "s" {
		return true
	}
	match := giphyEncodedParams.FindStringSubmatch(u.Path)
	if match == nil {
		return false
	}
	params, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(match[1], "="))
	return err == nil && slices.Contains(strings.Split(string(params), "&"), "ct=s")
}

func validateImageURL(u *url.URL) error {
	if IsGiphyImageURL(u.String()) || (u.Scheme == "https" && u.User == nil && (u.Host == "media.tenor.com" || u.Host == "powerups.s3.amazonaws.com")) {
		return nil
	}
	return validateMediaURL(u)
}

func ValidateImageURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid GroupMe image URL")
	}
	return validateImageURL(u)
}

func validateMediaURL(u *url.URL) error {
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || !strings.HasSuffix(u.Hostname(), ".groupme.com") {
		return &MediaURLError{
			Scheme:      mediaURLSchemeClass(u.Scheme),
			Host:        mediaURLHostClass(u.Hostname()),
			Domain:      mediaURLOutsideDomain(u.Hostname()),
			Credentials: u.User != nil,
			Port:        u.Port() != "",
		}
	}
	return nil
}

type MediaURLError struct {
	Scheme      string
	Host        string
	Domain      string
	Credentials bool
	Port        bool
}

func (e *MediaURLError) Error() string {
	if e.Domain != "" {
		return fmt.Sprintf("invalid GroupMe media URL (scheme %s, host %s, domain %s, credentials %t, port %t)", e.Scheme, e.Host, e.Domain, e.Credentials, e.Port)
	}
	return fmt.Sprintf("invalid GroupMe media URL (scheme %s, host %s, credentials %t, port %t)", e.Scheme, e.Host, e.Credentials, e.Port)
}

func mediaURLSchemeClass(scheme string) string {
	switch scheme {
	case "https", "http":
		return scheme
	case "":
		return "empty"
	default:
		return "other"
	}
}

func mediaURLHostClass(host string) string {
	lower := strings.ToLower(host)
	switch {
	case host == "":
		return "empty"
	case net.ParseIP(host) != nil:
		return "ip"
	case lower == "groupme.com":
		return "groupme.com"
	case strings.HasSuffix(host, ".groupme.com"):
		return "groupme subdomain"
	case strings.HasSuffix(lower, ".groupme.com"):
		return "groupme subdomain with uppercase"
	case strings.HasSuffix(lower, ".groupme.com."):
		return "groupme subdomain with trailing dot"
	case strings.HasSuffix(lower, ".giphy.com"):
		return "giphy"
	default:
		return "other"
	}
}

func mediaURLOutsideDomain(host string) string {
	if mediaURLHostClass(host) != "other" {
		return ""
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if suffix, icann := publicsuffix.PublicSuffix(host); !icann {
		if suffix == host {
			return "unknown"
		}
		return suffix
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return "unknown"
	}
	return domain
}

func NormalizeMediaURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || !strings.HasSuffix(u.Hostname(), ".groupme.com") {
		return rawURL
	}
	return "https" + rawURL[len("http"):]
}

// ValidateMediaURL checks a native attachment URL before putting it in a media ID.
func ValidateMediaURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid GroupMe media URL")
	}
	return validateMediaURL(u)
}

// Media URLs include bearer upload signatures. Never return a URL-bearing error
// or provider response body to the connector's logger.
func mediaError(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return fmt.Errorf("GroupMe media request failed: %w", uerr.Err)
	}
	return err
}

// HTTPError is a non-2xx response from a GroupMe endpoint that groupme-lib
// doesn't cover, so callers can tell rate limits from rejections and outages.
type HTTPError struct {
	Request    string
	StatusCode int
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", e.Request, e.StatusCode)
}

func mediaRequest(req *http.Request) (*http.Response, error) {
	return requestMedia(req, mediaHTTPClient, validateMediaURL)
}

func requestMedia(req *http.Request, client *http.Client, validate func(*url.URL) error) (*http.Response, error) {
	if err := validate(req.URL); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, mediaError(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, &HTTPError{Request: "GroupMe media request", StatusCode: resp.StatusCode}
	}
	return resp, nil
}

func readMedia(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > MaxMediaSize {
		return nil, fmt.Errorf("GroupMe media exceeds the 50 MB limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxMediaSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxMediaSize {
		return nil, fmt.Errorf("GroupMe media exceeds the 50 MB limit")
	}
	return data, nil
}
