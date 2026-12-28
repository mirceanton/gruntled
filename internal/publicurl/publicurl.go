// Package publicurl checks the address of the private UI. The server puts it into links and the UI answers to it, so both must
// accept the same ones.
package publicurl

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// basePath is what the path can look like. The rest could mean something else to ServeMux or a proxy.
var basePath = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*$`)

// Parse returns the host in lower case, without a port, and the path without a slash at its end. No error repeats the address,
// because it can contain a password.
func Parse(address string) (host, base string, err error) {
	public, err := url.Parse(address)
	if err != nil || public.Hostname() == "" || public.Scheme != "http" && public.Scheme != "https" {
		return "", "", errors.New("GRUNTLED_PUBLIC_URL must be the URL of the private UI")
	}
	if public.User != nil || strings.ContainsAny(address, "?#") {
		return "", "", errors.New("GRUNTLED_PUBLIC_URL can't have a user, a query or a fragment, because it is part of public links")
	}
	base = strings.TrimRight(public.EscapedPath(), "/")
	if !basePath.MatchString(base) {
		return "", "", errors.New("the path in GRUNTLED_PUBLIC_URL can only have letters, digits and . _ ~ - between its slashes, and no part can start with a dot")
	}
	return strings.ToLower(public.Hostname()), base, nil
}
