package envs

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

const (
	maxVars      = 500
	maxValueSize = 64 << 10
)

// ParseDotenv reads a .env file: KEY=VALUE, an optional export prefix, # comments, single quotes (literal), and double quotes (\n \" \\ escapes, may span lines).
func ParseDotenv(src string) (map[string]string, error) {
	out := map[string]string{}
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: want KEY=VALUE", i+1)
		}
		key := strings.TrimSpace(line[:eq])
		if !envKeyRe.MatchString(key) {
			return nil, fmt.Errorf("line %d: %q is not a valid variable name", i+1, key)
		}
		val := strings.TrimSpace(line[eq+1:])
		switch {
		case strings.HasPrefix(val, `"`):
			body := val[1:]
			start := i
			for !closedDouble(body) {
				i++
				if i >= len(lines) {
					return nil, fmt.Errorf("line %d: unterminated double quote", start+1)
				}
				body += "\n" + lines[i]
			}
			end := closingDouble(body)
			val = unescapeDouble(body[:end])
		case strings.HasPrefix(val, `'`):
			end := strings.IndexByte(val[1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("line %d: unterminated single quote", i+1)
			}
			val = val[1 : 1+end]
		default:
			if j := strings.Index(val, " #"); j >= 0 {
				val = strings.TrimSpace(val[:j])
			}
		}
		if len(val) > maxValueSize {
			return nil, fmt.Errorf("%s: value is larger than 64 KB", key)
		}
		out[key] = val
		if len(out) > maxVars {
			return nil, fmt.Errorf("more than %d variables", maxVars)
		}
	}
	return out, nil
}

func closedDouble(s string) bool { return closingDouble(s) >= 0 }

func closingDouble(s string) int {
	escaped := false
	for i := 0; i < len(s); i++ {
		switch {
		case escaped:
			escaped = false
		case s[i] == '\\':
			escaped = true
		case s[i] == '"':
			return i
		}
	}
	return -1
}

func unescapeDouble(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ---- Finding private addresses in service settings ----

var hostPortRe = regexp.MustCompile(`(?i)\b([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+|\d{1,3}(?:\.\d{1,3}){3}):(\d{2,5})\b`)

var defaultPorts = map[string]int{
	"postgres": 5432, "postgresql": 5432, "mysql": 3306, "mariadb": 3306, "redis": 6379, "rediss": 6379,
	"mongodb": 27017, "amqp": 5672, "amqps": 5671, "http": 80, "https": 443, "nats": 4222, "memcached": 11211,
}

// SuggestEndpoints finds host:port values in service settings that look private (RDS, ElastiCache, *.internal, *.svc.cluster.local, private IPs, etc.)
// for the app's "private addresses found in settings" list. It also recognizes KEY_HOST paired with KEY_PORT.
func SuggestEndpoints(settings map[string]map[string]string) []Endpoint {
	seen := map[string]Endpoint{}
	add := func(host string, port int) {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if port < 1 || port > 65535 || !looksPrivate(host) {
			return
		}
		seen[host+":"+strconv.Itoa(port)] = Endpoint{Host: host, Port: port}
	}
	for _, vars := range settings {
		for key, val := range vars {
			if u, err := url.Parse(strings.TrimSpace(val)); err == nil && u.Host != "" && u.Scheme != "" {
				p, _ := strconv.Atoi(u.Port())
				if p == 0 {
					p = defaultPorts[strings.ToLower(u.Scheme)]
				}
				add(u.Hostname(), p)
			}
			for _, m := range hostPortRe.FindAllStringSubmatch(val, -1) {
				p, _ := strconv.Atoi(m[2])
				add(m[1], p)
			}
			if strings.HasSuffix(key, "_HOST") || strings.HasSuffix(key, "_HOSTNAME") {
				prefix := strings.TrimSuffix(strings.TrimSuffix(key, "_HOSTNAME"), "_HOST")
				if p, err := strconv.Atoi(vars[prefix+"_PORT"]); err == nil {
					add(val, p)
				}
			}
		}
	}
	out := make([]Endpoint, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Port < out[j].Port
	})
	return out
}

var privateSuffixes = []string{
	".rds.amazonaws.com", ".cache.amazonaws.com", ".internal", ".local", ".svc", ".cluster.local", ".lan", ".corp",
	".es.amazonaws.com", ".mq.amazonaws.com", ".docdb.amazonaws.com", ".redshift.amazonaws.com",
}

func looksPrivate(host string) bool {
	if host == "" || host == "localhost" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() && !ip.IsLoopback()
	}
	for _, s := range privateSuffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}
