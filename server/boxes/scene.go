package boxes

import (
	"crypto/rand"
	"fmt"
	"strconv"
)

// scene.go — the scene URL itself is the key. When a box opens (spare row written, cold start, microVM) it gets a random scene key,
// and the scene URL is https://<id>-<key>.<suffix>: box ids are visible in app URLs, activity logs and screenshots, so knowing an id is not enough to build the URL.
// Boxes opened before migration 048 have no key and stay <id>.<suffix>. Scene URLs are always built through SceneHost, never assembled elsewhere.

const (
	sceneKeyLen      = 10
	sceneKeyAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// NewSceneKey makes a scene URL key: 10 lowercase alphanumerics (about 51 bits) from crypto/rand.
// Bytes 252 and above are discarded and redrawn (252 = 36×7) so every character is equally likely, unlike a plain modulo that favors the first letters.
func NewSceneKey() string {
	out := make([]byte, 0, sceneKeyLen)
	buf := make([]byte, 16)
	for len(out) < sceneKeyLen {
		if _, err := rand.Read(buf); err != nil {
			panic(fmt.Sprintf("crypto/rand: %v", err))
		}
		for _, c := range buf {
			if c < 252 && len(out) < sceneKeyLen {
				out = append(out, sceneKeyAlphabet[c%36])
			}
		}
	}
	return string(out)
}

// SceneHost builds the scene host name: with a key it is <id>-<key>.<suffix>, a single DNS label (the *.box wildcard certificate covers one level, so no extra dot);
// an empty key means a box from before migration 048: <id>.<suffix>.
func SceneHost(id, key, domain string) string {
	if key == "" {
		return id + "." + domain
	}
	return id + "-" + key + "." + domain
}

// PageAddress is how people open box pages: the scheme and port in front of the box's own host name.
// The zero value is https on the usual port.
type PageAddress struct {
	Scheme string
	Port   string
}

// URL is the address of a box page's host; "" for no host.
func (a PageAddress) URL(host string) string {
	if host == "" {
		return ""
	}
	scheme := a.Scheme
	if scheme == "" {
		scheme = "https"
	}
	if a.Port != "" {
		host += ":" + a.Port
	}
	return scheme + "://" + host
}

// ServiceHost builds the own host name <id>-<key>-<port>.<suffix> of another web service in the box, port being the port that service listens on in the box (targetPort).
// Still one DNS label; edge and boxd route to that service by it. Boxes without a key (opened before migration 048) have no such URL and get "".
func ServiceHost(id, key string, port int, domain string) string {
	if key == "" || port < 1 || port > 65535 {
		return ""
	}
	return id + "-" + key + "-" + strconv.Itoa(port) + "." + domain
}
