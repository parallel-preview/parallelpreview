package box

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// envfiles.go — an environment's service settings. On claim, control hands over env{service: {KEY: VALUE}}
// (imported from AWS ECS or uploaded as a .env), written as /work/.sbx/env/<service>.env (docker run
// --env-file format, values verbatim) and <service>.sh (export KEY='VALUE', for programs run directly to
// source). Only root can read them. Multi-line values don't fit in --env-file, so they are only in .sh.

var envServiceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func ValidateEnvSettings(env map[string]map[string]string) error {
	for svc, vars := range env {
		if !envServiceRe.MatchString(svc) {
			return fmt.Errorf("env: service name %q is not valid", svc)
		}
		for k := range vars {
			if !envNameRe.MatchString(k) {
				return fmt.Errorf("env[%s]: %q is not a valid environment variable name", svc, k)
			}
		}
	}
	return nil
}

// EnvironmentHosts collects the host names that reach the environment itself: the environment's private
// addresses plus the host of externalBaseUrl. Names declared as services don't count: those point at the box
// (or follow the wire mode) and are meant to be replaced.
func EnvironmentHosts(eps []PrivateEndpoint, externalBaseURL string, services []ServiceSpec) []string {
	declared := map[string]bool{}
	for _, s := range services {
		declared[strings.ToLower(s.Name)] = true
	}
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || declared[h] || seen[h] {
			return
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, e := range eps {
		add(e.Host)
	}
	if externalBaseURL != "" {
		if u, err := url.Parse(externalBaseURL); err == nil {
			add(u.Hostname())
		}
	}
	sort.Strings(out)
	return out
}

// pointsAtEnvironment returns the first environment host mentioned in value, or "" if none.
// It matches on host boundaries rather than plain contains: dev.example.com must not match notdev.example.com.
func pointsAtEnvironment(value string, hosts []string) string {
	v := strings.ToLower(value)
	for _, h := range hosts {
		for i := 0; ; {
			at := strings.Index(v[i:], h)
			if at < 0 {
				break
			}
			at += i
			beforeOK := at == 0 || !isHostByte(v[at-1])
			end := at + len(h)
			afterOK := end == len(v) || !isHostByte(v[end])
			if beforeOK && afterOK {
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

// WriteEnvFiles clears dir and writes it again; with an empty env it only clears.
// envHosts are the environment's own host names, and variables whose values mention them are marked. The
// easiest mistake in end-to-end tests is not knowing which variable connects to the dev database; dumping
// the whole config in as-is writes to real data.
func WriteEnvFiles(dir string, env map[string]map[string]string, envHosts []string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if len(env) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for svc, vars := range env {
		keys := make([]string, 0, len(vars))
		for k := range vars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var envf, shf strings.Builder
		for _, k := range keys {
			v := vars[k]
			if host := pointsAtEnvironment(v, envHosts); host != "" {
				warn := fmt.Sprintf("# %s points at %s — that is the environment itself, not this box; writing through it changes real data\n", k, host)
				envf.WriteString(warn)
				shf.WriteString(warn)
			}
			if strings.ContainsAny(v, "\n\r") {
				fmt.Fprintf(&envf, "# %s has a multi-line value; it is only in %s.sh\n", k, svc)
			} else {
				fmt.Fprintf(&envf, "%s=%s\n", k, v)
			}
			fmt.Fprintf(&shf, "export %s=%s\n", k, shellQuote(v))
		}
		if err := os.WriteFile(filepath.Join(dir, svc+".env"), []byte(envf.String()), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, svc+".sh"), []byte(shf.String()), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}
