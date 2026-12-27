package envs

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// notable.go — the variables in a service's settings worth reading first. A service often has hundreds of names, and an agent
// usually needs only three kinds: connections (values pointing at the environment itself: DSNs, private APIs), permissions
// (admin lists, allowlists: dev and prod have different sets), and modes (SERVER_MODE=dev may turn JWT off, so a fix to auth
// would pass its test falsely). The box-start summary lists only these and a total; everything else is in the env file.

const (
	NotableConnection = "connection"
	NotablePermission = "permission"
	NotableMode       = "mode"
)

// maxNotable caps how many are listed per service; more would bring back the too-many-names problem, so the rest are only counted.
const maxNotable = 15

// NotableSetting is one variable worth reading first. Values are never shown, with two exceptions: a connection shows the environment host it points at,
// and a mode shows its value when it is a simple word that boxd's output masking would show anyway (shorter than 8 characters, or a name that doesn't look secret).
type NotableSetting struct {
	Key   string `json:"key"`
	Kind  string `json:"kind"`
	Host  string `json:"host,omitempty"`
	Value string `json:"value,omitempty"`
}

// secretWords matches boxd's masking rules: values whose names contain these words never appear in the summary.
var secretWords = []string{"SECRET", "TOKEN", "PASSWORD", "PASSWD", "PWD", "KEY", "CREDENTIAL", "AUTH", "PRIVATE", "SIGNATURE", "SALT", "COOKIE", "SESSION", "DSN"}

var (
	nameTokenRe = regexp.MustCompile(`[A-Z0-9]+`)
	plainValue  = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,32}$`)
)

// environmentHosts are the hosts that reach the environment itself: each connection's private addresses plus the externalBaseUrl host.
func environmentHosts(conns []*Connection, externalBaseURL string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, c := range conns {
		for _, ep := range c.Endpoints {
			add(ep.Host)
		}
	}
	if externalBaseURL != "" {
		if u, err := url.Parse(externalBaseURL); err == nil {
			add(u.Hostname())
		}
	}
	// Longest first: when both db.dev.internal and dev.internal are listed, db.dev.internal in a value counts as the former.
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// PointsAtEnvironment returns the first environment host mentioned in the value, or "" if none.
// Like boxd's "points at" marking in the env file, it matches on boundaries: dev.example.com does not match notdev.example.com.
func PointsAtEnvironment(value string, hosts []string) string {
	v := strings.ToLower(value)
	for _, h := range hosts {
		for i := 0; ; {
			at := strings.Index(v[i:], h)
			if at < 0 {
				break
			}
			at += i
			end := at + len(h)
			if (at == 0 || !isHostByte(v[at-1])) && (end == len(v) || !isHostByte(v[end])) {
				return h
			}
			i = at + 1
		}
	}
	return ""
}

func isHostByte(c byte) bool {
	return c == '.' || c == '-' || c == '_' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func nameTokens(key string) []string {
	return nameTokenRe.FindAllString(strings.ToUpper(key), -1)
}

func hasToken(tokens []string, pred func(string) bool) bool {
	for _, t := range tokens {
		if pred(t) {
			return true
		}
	}
	return false
}

// isPermissionSetting: "who may do what" settings such as admin lists, allowlists and blocklists.
func isPermissionSetting(key string) bool {
	k := strings.ToUpper(key)
	for _, w := range []string{"ALLOWLIST", "ALLOW_LIST", "WHITELIST", "WHITE_LIST", "BLOCKLIST", "BLACKLIST", "ALLOWED_", "SUPERUSER", "SUPER_USER"} {
		if strings.Contains(k, w) {
			return true
		}
	}
	return hasToken(nameTokens(key), func(t string) bool {
		return strings.HasPrefix(t, "ADMIN") || t == "ACL" || t == "ACLS" || t == "ALLOWED" || t == "OWNERS" || t == "MODERATORS"
	})
}

// isModeSetting: settings that switch the whole service's behavior. Dev values often turn checks off, so testing that path here can pass falsely.
func isModeSetting(key string) bool {
	tokens := nameTokens(key)
	if len(tokens) == 0 {
		return false
	}
	switch tokens[len(tokens)-1] {
	case "MODE", "STAGE", "ENV", "ENVIRONMENT":
		return true
	}
	if hasToken(tokens, func(t string) bool {
		return t == "BYPASS" || t == "DEBUG" || t == "INSECURE" || t == "MOCK" || t == "MOCKS" || t == "FAKE" || t == "DRYRUN"
	}) {
		return true
	}
	// Switches that turn a check off, such as SKIP_AUTH, DISABLE_JWT_CHECK, AUTH_DISABLED, NO_VERIFY.
	off := hasToken(tokens, func(t string) bool { return t == "SKIP" || t == "DISABLE" || t == "DISABLED" || t == "NO" })
	checks := hasToken(tokens, func(t string) bool {
		switch t {
		case "AUTH", "JWT", "VERIFY", "VERIFICATION", "CSRF", "CHECK", "CHECKS", "SIGNATURE", "SSL", "TLS", "CAPTCHA":
			return true
		}
		return false
	})
	return off && checks
}

func secretLooking(key string) bool {
	k := strings.ToUpper(key)
	for _, w := range secretWords {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

// NotableSettings picks connection, mode and permission settings from one service (sorted by name), at most maxNotable; the second result is how many were left out.
// hosts are the environment hosts from environmentHosts.
func NotableSettings(vars map[string]string, hosts []string) ([]NotableSetting, int) {
	out := []NotableSetting{}
	for _, k := range sortedKeys(vars) {
		v := vars[k]
		switch {
		case PointsAtEnvironment(v, hosts) != "":
			out = append(out, NotableSetting{Key: k, Kind: NotableConnection, Host: PointsAtEnvironment(v, hosts)})
		case isModeSetting(k):
			// Values follow boxd's masking: shorter than 8 characters are never masked (true, dev, 1); longer ones only when the name doesn't look secret.
			n := NotableSetting{Key: k, Kind: NotableMode}
			if plainValue.MatchString(v) && (len(v) < 8 || !secretLooking(k)) {
				n.Value = v
			}
			out = append(out, n)
		case isPermissionSetting(k):
			out = append(out, NotableSetting{Key: k, Kind: NotablePermission})
		}
	}
	// Connections and modes first (the two that most often mislead), then permissions; by name within each kind.
	rank := map[string]int{NotableConnection: 0, NotableMode: 1, NotablePermission: 2}
	sort.SliceStable(out, func(i, j int) bool { return rank[out[i].Kind] < rank[out[j].Kind] })
	if len(out) > maxNotable {
		return out[:maxNotable], len(out) - maxNotable
	}
	return out, 0
}
