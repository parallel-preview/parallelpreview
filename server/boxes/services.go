package boxes

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// services.go validates sandbox_start input with the same rules as boxd's wiring table: service names are hostnames, ports 1 to 65535, no duplicates;
// externalBaseUrl is http(s)://host[/path] with no query, fragment or credentials.

var serviceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// The second form of a service name: a private address range (CIDR or a single IPv4). For systems that connect by IP taken from their
// own registry rather than by name: once declared, connections from the box to that port in that range go to the box itself. Only private addresses are accepted;
// declaring a public one would hijack the box's outbound connections too. Same rules as boxd's wiring table.
var serviceAddrRanges = []*net.IPNet{
	mustCIDR("10.0.0.0/8"),
	mustCIDR("172.16.0.0/12"),
	mustCIDR("192.168.0.0/16"),
	mustCIDR("100.64.0.0/10"),
}

const serviceAddrRangeHint = "inside 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 or 100.64.0.0/10"

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// ParseServiceAddrRange parses a service name as a private address range: (range, true, nil) is an address, (nil, false, nil) a plain hostname,
// (nil, true, err) written as an address but invalid.
func ParseServiceAddrRange(name string) (*net.IPNet, bool, error) {
	looksAddr := strings.Contains(name, "/") || net.ParseIP(name) != nil
	if !looksAddr {
		return nil, false, nil
	}
	var n *net.IPNet
	if strings.Contains(name, "/") {
		ip, parsed, err := net.ParseCIDR(name)
		if err != nil {
			return nil, true, fmt.Errorf("%q is not a valid IPv4 address range", name)
		}
		if ip.To4() == nil {
			return nil, true, fmt.Errorf("%q is not IPv4; address ranges are IPv4 only", name)
		}
		n = parsed
	} else {
		ip := net.ParseIP(name).To4()
		if ip == nil {
			return nil, true, fmt.Errorf("%q is not IPv4; address ranges are IPv4 only", name)
		}
		n = &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)}
	}
	for _, priv := range serviceAddrRanges {
		if priv.Contains(n.IP) {
			ones, _ := n.Mask.Size()
			privOnes, _ := priv.Mask.Size()
			if ones >= privOnes {
				return n, true, nil
			}
		}
	}
	return nil, true, fmt.Errorf("address range %q must be %s", name, serviceAddrRangeHint)
}

// boxdPorts are the ports boxd itself listens on in the box (scene entry and the API control uses). Tenant programs cannot listen on them,
// so services declared on these ports must set targetPort, and targetPort cannot be one of them. Same rules as boxd's wiring table.
var boxdPorts = map[int]string{80: "boxd's scene entry", 9095: "boxd's API"}

// FeatureTargetPort is the feature boxd reports when it understands services[].targetPort. Older boxd silently ignores targetPort
// (extra JSON fields are not errors), so control passes targetPort only to boxes that reported this feature.
const FeatureTargetPort = "targetport"

// FeatureScenePorts is the feature boxd reports when its scene entry reads -<port> from Host and forwards to the web service whose targetPort is that port.
// Boxes without it only get the scene URL (the first service); other services get no URL.
const FeatureScenePorts = "scene-ports"

// F1 box-to-box:
//
//	FeatureLink         the linked box (A) has GET /link in its boxd.
//	FeatureEndpoints    the linking box (B) has POST /endpoints in its boxd, so links can be added while it runs.
//	FeatureAddrPerName  B's boxd gives each name its own address (F0): a link on port 80 does not collide with boxd itself.
const (
	FeatureLink        = "link"
	FeatureEndpoints   = "endpoints"
	FeatureAddrPerName = "addr-per-name"
)

// FeatureTakeOver: when boxd's POST /wire carries port and takeOver, a name:port that is a link or environment address is switched to the service in the box
// while the address stays (sandbox_wire with port or version). Older images without it: link names get 409, environment addresses still go through the connector.
const FeatureTakeOver = "take-over"

// FeatureWebMark: boxd's POST /wire understands web, marking (or unmarking) a service as web on a running box; marked ones get their own scene URL <id>-<key>-<targetPort>,
// and mode may be omitted (routing unchanged). Older images without it ignore web (extra fields silently dropped), so only services marked web at claim and the first service are reachable;
// control therefore passes web only to boxes that reported it, and Wire rejects the rest up front, explaining what it takes to reach them (webOpensOnOldBoxd).
const FeatureWebMark = "web-mark"

// FeatureReviewBar: the /_sbx/review.js boxd injects into scene HTML (the loader for the product page's review toolbar) reads psbx-review only from the URL fragment.
// Only when box data carries reviewBar does the app append psbx-review to the product URL's fragment for "use it" in the browser;
// a boxd that reports review-hello loads it only after the use-it page says hello (postMessage), and without this feature the app opens the product URL as is;
// even older images with no loader do not report it either, where it would be useless and give hash-routed products an unknown fragment.
// Not in boxd-features.required: control only passes it on to the app, images reporting review-hello lack it, and deploys should not be blocked by it.
const FeatureReviewBar = "review-bar"

// FeatureCapture: when boxd's exec carries capture, it records the screen while this step changes it and takes a shot at the end; control fetches it with POST /capture/upload (media.go).
const FeatureCapture = "capture"

var boxIDRe = regexp.MustCompile(`^[a-z0-9]{6,32}$`)

// ServiceView is a service as returned to agents and the app: what was declared, plus the URL to open it from outside in a browser.
// Responses only, never stored: ServiceSpec is the shape stored in boxes.services, and a url sent by a client must not be stored with it.
type ServiceView struct {
	ServiceSpec
	// URL is set only for services marked web: the first service gets the scene URL, others <id>-<key>-<targetPort> (the box's boxd must report scene-ports).
	URL string `json:"url,omitempty"`
	// Run is how the published version (F2) is doing in the box now; it overrides the record stored in ServiceSpec (which is for control's own use).
	Run *ServiceRunView `json:"run,omitempty"`
	// LastProxyError appears only in sandbox_status: the last time in the past 30 minutes a request through its URL could not reach this service via boxd (refused, timed out, or it returned 5xx).
	LastProxyError *SceneProxyError `json:"lastProxyError,omitempty"`
}

// ValidateServices checks the declared services. One port may have several names (e.g. a hostname and an address range): a name is only how it is found; targetPort is the program in the box.
func ValidateServices(specs []ServiceSpec) error {
	names := map[string]bool{}
	for i, s := range specs {
		if err := validateService(fmt.Sprintf("services[%d]", i), s); err != nil {
			return err
		}
		if names[s.Name] {
			return fmt.Errorf("services has duplicate name %q", s.Name)
		}
		names[s.Name] = true
	}
	return nil
}

// EnvNeedsVersion is the message for env without version, shared by sandbox_start's services[] and sandbox_wire.
const EnvNeedsVersion = "env goes with version, the published version to run; for your own process pass -e to docker run"

func validateService(field string, s ServiceSpec) error {
	if len(s.Env) > 0 {
		if s.Version == "" {
			return fmt.Errorf("%s (%s): %s", field, s.Name, EnvNeedsVersion)
		}
		if err := validateVersionEnv(field, s); err != nil {
			return err
		}
	}
	if s.FromBox != "" || s.FromPort != 0 {
		return validateLink(field, s)
	}
	if s.ContainerPort != 0 && s.Version == "" {
		return fmt.Errorf("%s (%s): containerPort goes with version, the published version to run", field, s.Name)
	}
	if s.ContainerPort < 0 || s.ContainerPort > 65535 {
		return fmt.Errorf("%s.containerPort %d is outside 1 to 65535", field, s.ContainerPort)
	}
	rng, isAddr, err := ParseServiceAddrRange(s.Name)
	if err != nil {
		return fmt.Errorf("%s.name: %w", field, err)
	}
	if isAddr && rng == nil {
		return fmt.Errorf("%s.name %q is not a valid address range", field, s.Name)
	}
	if !isAddr && (!serviceNameRe.MatchString(s.Name) || len(s.Name) > 253) {
		return fmt.Errorf("%s.name %q must be a hostname (lowercase letters, digits, - and .) or a private IPv4 address range %s", field, s.Name, serviceAddrRangeHint)
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("%s.port %d is outside 1 to 65535", field, s.Port)
	}
	if s.TargetPort != 0 && (s.TargetPort < 1 || s.TargetPort > 65535) {
		return fmt.Errorf("%s.targetPort %d is outside 1 to 65535", field, s.TargetPort)
	}
	if what, ok := boxdPorts[s.Target()]; ok {
		if s.TargetPort == 0 {
			return fmt.Errorf("%s (%s): port %d in the box is %s; add targetPort, the port your process listens on — callers keep dialing %s:%d", field, s.Name, s.Port, what, s.Name, s.Port)
		}
		return fmt.Errorf("%s (%s): targetPort %d in the box is %s; your process has to listen on another port", field, s.Name, s.TargetPort, what)
	}
	return nil
}

// Limits on a version container's env: how many, how long each value, and the total. Names follow shell variable rules; SBX_BOX_ID is set by the box itself.
const (
	maxVersionEnv      = 64
	maxVersionEnvValue = 4096
	maxVersionEnvTotal = 32 << 10
)

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func validateVersionEnv(field string, s ServiceSpec) error {
	if len(s.Env) > maxVersionEnv {
		return fmt.Errorf("%s (%s): env has %d variables; at most %d", field, s.Name, len(s.Env), maxVersionEnv)
	}
	total := 0
	for k, v := range s.Env {
		switch {
		case !envNameRe.MatchString(k):
			return fmt.Errorf("%s (%s): env name %q must be letters, digits and _, not starting with a digit", field, s.Name, k)
		case k == "SBX_BOX_ID":
			return fmt.Errorf("%s (%s): env cannot set SBX_BOX_ID; the box sets it", field, s.Name)
		case len(v) > maxVersionEnvValue:
			return fmt.Errorf("%s (%s): env %s is %d bytes; at most %d", field, s.Name, k, len(v), maxVersionEnvValue)
		case strings.ContainsRune(v, 0):
			return fmt.Errorf("%s (%s): env %s contains a NUL byte", field, s.Name, k)
		}
		total += len(k) + len(v)
	}
	if total > maxVersionEnvTotal {
		return fmt.Errorf("%s (%s): env is %d bytes in all; at most %d", field, s.Name, total, maxVersionEnvTotal)
	}
	return nil
}

// validateLink checks a link (F1): the name is a hostname, port 1–65535, fromBox looks like a box id,
// no web or targetPort (those belong to the other box), and fromPort cannot be boxd's own 80 or 9095.
func validateLink(field string, s ServiceSpec) error {
	if s.FromBox == "" {
		return fmt.Errorf("%s (%s): fromPort goes with fromBox, the box this name points at", field, s.Name)
	}
	if s.Version != "" {
		return fmt.Errorf("%s (%s): a link cannot also run a published version; use either fromBox or version", field, s.Name)
	}
	if _, isAddr, _ := ParseServiceAddrRange(s.Name); isAddr {
		return fmt.Errorf("%s.name %q: a link needs a host name, not an address", field, s.Name)
	}
	if !serviceNameRe.MatchString(s.Name) || len(s.Name) > 253 {
		return fmt.Errorf("%s.name %q must be a hostname (lowercase letters, digits, - and .)", field, s.Name)
	}
	if !boxIDRe.MatchString(s.FromBox) {
		return fmt.Errorf("%s (%s): fromBox %q is not a box id", field, s.Name, s.FromBox)
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("%s.port %d is outside 1 to 65535", field, s.Port)
	}
	if s.Web {
		return fmt.Errorf("%s (%s): a link cannot be web; mark web on the service in box %s itself", field, s.Name, s.FromBox)
	}
	if s.TargetPort != 0 {
		return fmt.Errorf("%s (%s): a link has no targetPort; fromPort is the port in box %s", field, s.Name, s.FromBox)
	}
	if s.FromPort != 0 && (s.FromPort < 1 || s.FromPort > 65535) {
		return fmt.Errorf("%s.fromPort %d is outside 1 to 65535", field, s.FromPort)
	}
	if what, own := boxdPorts[s.FromPort]; own {
		return fmt.Errorf("%s (%s): fromPort %d in box %s is %s; point it at the port your process listens on there", field, s.Name, s.FromPort, s.FromBox, what)
	}
	return nil
}

// splitLinks splits declarations into the box's own services and links (F1): boxd takes only the former as services; a link is a private address on its side.
func splitLinks(specs []ServiceSpec) (services, links []ServiceSpec) {
	for _, s := range specs {
		if s.IsLink() {
			links = append(links, s)
		} else {
			services = append(services, s)
		}
	}
	if services == nil {
		services = []ServiceSpec{}
	}
	return services, links
}

// RequiredFeatures is what this set of services needs the box's own boxd to support: a targetPort (always for port 80 and 9095) needs targetport;
// a link needs one address per name (addr-per-name): a link is a private address in the box, and older boxd would listen on the real port.
func RequiredFeatures(specs []ServiceSpec) []string {
	need := []string{}
	target, link := false, false
	for _, s := range specs {
		target = target || (!s.IsLink() && s.TargetPort != 0 && s.TargetPort != s.Port)
		link = link || s.IsLink()
	}
	if target {
		need = append(need, FeatureTargetPort)
	}
	if link {
		need = append(need, FeatureAddrPerName)
	}
	return need
}

// MissingFeatures returns the items of need that have lacks.
func MissingFeatures(need, have []string) []string {
	var missing []string
	for _, n := range need {
		found := false
		for _, h := range have {
			if h == n {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, n)
		}
	}
	return missing
}

// BoxdFeatureError: this box's boxd cannot do what the requested settings need. Older boxd silently ignores new fields, so it is better not to send them and to say so clearly.
type BoxdFeatureError struct {
	BoxID       string
	BoxdVersion string
	Missing     []string
}

// featureHints is what the agent can do when a given feature is missing, so the advice matches the feature
// (a single generic hint about ports 80 and 9095 is irrelevant when, say, screen-orientation is missing).
var featureHints = map[string]string{
	FeatureTargetPort:        "start a new box, or declare the service on the port your process listens on, without targetPort and not on port 80 or 9095",
	FeatureAddrPerName:       "start the box without links (services with fromBox), or try again after the box image is updated",
	featureScreenOrientation: "start it with orientation landscape",
}

func (e *BoxdFeatureError) Error() string {
	version := e.BoxdVersion
	if version == "" {
		version = "an older version"
	}
	var hints []string
	for _, f := range e.Missing {
		hint, ok := featureHints[f]
		if !ok {
			hint = "leave out the setting that needs " + f + ", or try again after the box image is updated"
		}
		if !slices.Contains(hints, hint) {
			hints = append(hints, hint)
		}
	}
	return fmt.Sprintf("box %s runs boxd %s, which does not support %s yet (it would silently ignore it): %s",
		e.BoxID, version, strings.Join(e.Missing, ", "), strings.Join(hints, "; "))
}

func ValidateExternalBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("externalBaseUrl is not a valid URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("externalBaseUrl must be http(s)://host[/path], got %q", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("externalBaseUrl must not carry a query, fragment or credentials")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

func ValidateSecretNames(names []string) error {
	seen := map[string]bool{}
	for _, n := range names {
		if !SecretNameRe.MatchString(n) {
			return fmt.Errorf("secret name %q must match %s", n, SecretNameRe.String())
		}
		if seen[n] {
			return fmt.Errorf("secret %q listed twice", n)
		}
		seen[n] = true
	}
	return nil
}
