package boxes

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// versions_run.go — runs a published version directly when a box opens (services[].version).
// boxd is unchanged: control runs docker pull and docker run in the box as background commands, and the name follows the usual rule (name:port → targetPort) to the container's published port.
// Only pure functions here: how a version is resolved, what the container is called, how targetPort is chosen, and what runs in the box.

// versionPortFrom is where automatic targetPort selection starts: when the declared port is boxd's own or already in use, search upward from here.
const versionPortFrom = 20000

// ResolveVersion finds ref (a version id or label) among the tenant's published versions. Several services may share a label (api's v2, billing's v2);
// then it picks the one whose service name equals the declared name or its first segment (billing in billing.acme.internal); if still ambiguous it returns 400 listing the choices.
func ResolveVersion(versions []*Version, name, ref string) (*Version, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, userErr(400, "services (%s): version is empty; pass a label or versionId from sandbox_versions", name)
	}
	for _, v := range versions {
		if v.ID == ref {
			return v, nil
		}
	}
	var byLabel []*Version
	for _, v := range versions {
		if v.Label == ref {
			byLabel = append(byLabel, v)
		}
	}
	if len(byLabel) == 0 {
		return nil, userErr(400, "services (%s): no published version with label or id %q; sandbox_versions lists them", name, ref)
	}
	if len(byLabel) == 1 {
		return byLabel[0], nil
	}
	first, _, _ := strings.Cut(name, ".")
	var match []*Version
	for _, v := range byLabel {
		if v.Service == name || v.Service == first {
			match = append(match, v)
		}
	}
	if len(match) == 1 {
		return match[0], nil
	}
	choices := make([]string, 0, len(byLabel))
	for _, v := range byLabel {
		choices = append(choices, v.Service+"/"+v.Label+" → "+v.ID)
	}
	sort.Strings(choices)
	return nil, userErr(400, "services (%s): label %q is published for several services (%s); pass the versionId instead", name, ref, strings.Join(choices, ", "))
}

var containerNameUnsafe = regexp.MustCompile(`[^a-z0-9-]+`)

// versionContainerName is the name of the container running this service: psbx-svc-<name>, keeping only lowercase alphanumerics and -. One container per name per box; a rerun removes the old one first.
func versionContainerName(name string) string {
	slug := strings.Trim(containerNameUnsafe.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(slug) > 50 {
		slug = strings.Trim(slug[:50], "-")
	}
	if slug == "" {
		slug = "service"
	}
	return "psbx-svc-" + slug
}

// pickTargetPort: the declared port is used as-is if it is not boxd's own and no other service in the box uses it; otherwise the first unused port from 20000 upward.
func pickTargetPort(port int, used map[int]bool) int {
	if _, own := boxdPorts[port]; !own && !used[port] {
		return port
	}
	for p := versionPortFrom; p <= 65535; p++ {
		if _, own := boxdPorts[p]; !own && !used[p] {
			return p
		}
	}
	return 0
}

// versionRun is what is needed to start a version in a box.
type versionRun struct {
	Image     string
	VersionID string
	Label     string
	// EnvService is the service name the version was registered with: when the box has an environment with /work/.sbx/env/<it>.env, it is passed into the container (the environment's settings for this service).
	EnvService string
	Container  string
	// TargetPort is the container's port published on the box; the name rule forwards here.
	TargetPort int
	// ContainerPort is the port the program in the container listens on; 0 means use the image's EXPOSE: exactly one TCP port is used, none falls back to Port, several fails.
	ContainerPort int
	Port          int
	// Env is extra environment variables (services[].env), added after --env-file; same names override the settings file.
	Env map[string]string
}

// shq wraps a string as a bash single-quoted string.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// versionRunScript is the bash that starts a version in the box: pull, decide the container port, docker run, wait until it listens; on failure it prints the container's last 50 log lines.
// Messages are in English: the agent reads them from run.error and the log in sandbox_status.
func versionRunScript(r versionRun) string {
	cport := ""
	if r.ContainerPort > 0 {
		cport = strconv.Itoa(r.ContainerPort)
	}
	// A version's service name and label are filled in by the tenant at publish time: always set them as single-quoted variables first and reference those, never splice them into commands
	var b strings.Builder
	fmt.Fprintf(&b, "set -u\nimg=%s\nname=%s\ncport=%s\nwhat=%s\nenvfile=%s\n",
		shq(r.Image), shq(r.Container), shq(cport), shq(r.EnvService+"@"+r.Label), shq("/work/.sbx/env/"+r.EnvService+".env"))
	b.WriteString("echo \"pulling $img ($what)\"\n")
	b.WriteString("docker pull -q \"$img\" || { echo \"docker pull failed for $img\"; exit 1; }\n")
	fmt.Fprintf(&b, `if [ -z "$cport" ]; then
  tcp=$(docker image inspect -f '{{range $p, $_ := .Config.ExposedPorts}}{{$p}} {{end}}' "$img" | tr ' ' '\n' | sed -n 's#/tcp$##p')
  n=$(printf '%%s\n' "$tcp" | grep -c .)
  if [ "$n" = 1 ]; then cport=$tcp
  elif [ "$n" = 0 ]; then cport=%d
  else echo "the image exposes several TCP ports ($(echo $tcp)); declare the service with containerPort"; exit 1
  fi
fi
`, r.Port)
	b.WriteString("docker rm -f \"$name\" >/dev/null 2>&1 || true\n")
	b.WriteString("set --\n[ -f \"$envfile\" ] && set -- --env-file \"$envfile\"\n")
	keys := make([]string, 0, len(r.Env))
	for k := range r.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "set -- \"$@\" -e %s\n", shq(k+"="+r.Env[k]))
	}
	fmt.Fprintf(&b, "docker run -d --name \"$name\" --restart unless-stopped --label psbx.version=%s \"$@\" -e SBX_BOX_ID -p %d:\"$cport\" \"$img\" >/dev/null || { echo \"docker run failed\"; exit 1; }\n", shq(r.VersionID), r.TargetPort)
	// Wait until the program in the container really listens: connect to the container's own IP, not the port published on the box (docker-proxy accepts connections as soon as it runs, which would count as success too early)
	fmt.Fprintf(&b, `exited=0
for i in $(seq 1 120); do
  cip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$name" 2>/dev/null | awk '{print $1}')
  if [ -n "$cip" ] && timeout 2 bash -c "exec 3<>/dev/tcp/$cip/$cport" 2>/dev/null; then
    echo "running: container $name listens on $cport, published on %d"; exit 0
  fi
  # Exiting once counts as failure: --restart keeps bringing it back so it flickers up and down; don't wait for the timeout
  st=$(docker inspect -f '{{.State.Running}} {{.RestartCount}}' "$name" 2>/dev/null)
  if [ "$st" != "true 0" ]; then exited=1; restarts=${st#* }; break; fi
  sleep 1
done
if [ "$exited" = 1 ]; then
  echo "the container exited before it listened on port $cport (restarts: ${restarts:-unknown})"
else
  echo "the container did not start listening on port $cport within 120 s"
fi
docker logs --tail 50 "$name" 2>&1
exit 1
`, r.TargetPort)
	return b.String()
}
