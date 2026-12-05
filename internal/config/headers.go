package config

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

const reservedHeaderPrefix = "X-Doorstep-"

var clientHeaders = []string{"Host", "Content-Length", "Transfer-Encoding", "Connection", "Upgrade", "Keep-Alive", "Proxy-Connection", "TE", "Trailer"}

var errCleartextHeaders = errors.New("plain http would send the headers from value_env or value_file unencrypted; use https, or set allow_http_auth: true if the network path is trusted")

type Header struct {
	Name      string `yaml:"name"`
	Value     string `yaml:"value"`
	ValueEnv  string `yaml:"value_env"`
	ValueFile string `yaml:"value_file"`
}

func (h Header) secret() bool {
	return h.ValueEnv != "" || h.ValueFile != ""
}

func (n Notification) HeaderValue(h Header) SecretRef {
	return SecretRef{Label: n.label("header " + h.Name), Value: h.Value, Env: h.ValueEnv, File: h.ValueFile}
}

func (n Notification) CheckEndpoint(rawURL string) error {
	if n.sendsHeadersInCleartext(rawURL) {
		return fmt.Errorf("%s: %w", n.label("url"), errCleartextHeaders)
	}
	return nil
}

func (n Notification) sendsHeadersInCleartext(rawURL string) bool {
	if n.AllowHTTPAuth {
		return false
	}
	for _, h := range n.Headers {
		if h.secret() {
			return isCleartextRemote(rawURL)
		}
	}
	return false
}

func ValidateHeaderValue(v string) error {
	for _, r := range v {
		if (r < ' ' && r != '\t') || r == 0x7f {
			return errors.New("must not contain control characters such as line breaks")
		}
	}
	return nil
}

func validateHeaderName(name string) error {
	switch {
	case name == "":
		return errors.New("is required")
	case strings.IndexFunc(name, func(r rune) bool { return !isHeaderTokenRune(r) }) >= 0:
		return fmt.Errorf("%q is not a valid HTTP header name", name)
	case strings.EqualFold(name, "Content-Type"):
		return fmt.Errorf("%q is set by doorstep", name)
	case slices.ContainsFunc(clientHeaders, func(h string) bool { return strings.EqualFold(h, name) }):
		return fmt.Errorf("%q is set by the HTTP client", name)
	case len(name) >= len(reservedHeaderPrefix) && strings.EqualFold(name[:len(reservedHeaderPrefix)], reservedHeaderPrefix):
		return fmt.Errorf("%q uses the %s prefix that doorstep reserves for its own headers", name, reservedHeaderPrefix)
	}
	return nil
}

func isHeaderTokenRune(r rune) bool {
	return isAlnum(r) || strings.ContainsRune("!#$%&'*+-.^_`|~", r)
}

func validateHeaders(r reporter, n Notification) {
	seen := make(map[string]int, len(n.Headers))
	for i, h := range n.Headers {
		prefix := fmt.Sprintf("headers[%d]", i)
		if err := validateHeaderName(h.Name); err != nil {
			r.check(prefix+".name", err)
		} else if first, dup := seen[http.CanonicalHeaderKey(h.Name)]; dup {
			r.addf(prefix+".name", "duplicate of headers[%d]", first)
		} else {
			seen[http.CanonicalHeaderKey(h.Name)] = i
		}
		exactlyOne(r, []field{{prefix + ".value", h.Value}, {prefix + ".value_env", h.ValueEnv}, {prefix + ".value_file", h.ValueFile}})
		if h.Value != "" {
			r.check(prefix+".value", ValidateHeaderValue(h.Value))
		}
		if h.ValueEnv != "" {
			r.check(prefix+".value_env", validateEnvName(h.ValueEnv))
		}
		if h.ValueFile != "" {
			r.check(prefix+".value_file", validateSecretFile(h.ValueFile))
		}
	}
	if n.URL != "" && n.sendsHeadersInCleartext(n.URL) {
		r.check("url", errCleartextHeaders)
	}
}
