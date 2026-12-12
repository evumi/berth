package core

import (
	"regexp"
	"strings"
)

var artifactKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var proxyPath = regexp.MustCompile(`^/([a-zA-Z0-9_~.-]+/)+$`)

func ValidArtifactStateKey(key string) bool { return artifactKey.MatchString(key) }

// Proxies match whole path segments and cannot shadow panel-owned endpoints.
func ValidStaticProxyPrefix(prefix string) bool {
	return len(prefix) <= 256 && proxyPath.MatchString(prefix) && !strings.HasPrefix(strings.ToLower(prefix), "/_berth/") &&
		!strings.Contains(prefix, "/../") && !strings.Contains(prefix, "/./")
}
