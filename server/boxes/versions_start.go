package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// versions_start.go — run published versions from the start of a box: services[{name, port, version, containerPort?}].
// At start the version is resolved (ResolveVersion in versions_run.go), a targetPort is picked, and the version id
// and image are stored in the service's JSON. When the box first becomes ready, a background command runs in it
// (versionRunScript: pull, docker run, wait for it to listen), once per claim; the name is routed by the usual
// rule (name:port → targetPort) to the container's published port. sandbox_start does not wait for it: the state
// is in sandbox_status services[].run.

// ServiceRunView is sandbox_status services[].run: how this published version is doing in the box right now.
type ServiceRunView struct {
	State     string `json:"state"` // starting, running, exited, failed, not_started; unknown when the box is frozen or stopped and cannot be asked
	Image     string `json:"image"`
	VersionID string `json:"versionId"`
	Label     string `json:"label,omitempty"`
	Container string `json:"container"`
	LogPath   string `json:"logPath,omitempty"`
	Error     string `json:"error,omitempty"`
}

// resolveVersions handles services[].version at start: it resolves the version id and image, picks a targetPort
// when none is given (counting up from 20000 when port is 80/9095 or used by another service), and records the
// label and the service name the version was published under. image and run sent by the agent are always dropped.
func (s *Service) resolveVersions(ctx context.Context, tenantID string, specs []ServiceSpec) ([]ServiceSpec, error) {
	out := make([]ServiceSpec, len(specs))
	hasVersion := false
	for i, spec := range specs {
		spec.Image, spec.Run = "", nil
		out[i] = spec
		hasVersion = hasVersion || spec.Version != ""
	}
	if !hasVersion {
		return out, nil
	}
	versions, err := s.store.ListVersions(ctx, tenantID, "")
	if err != nil {
		return nil, err
	}
	used := map[int]bool{}
	for _, spec := range out {
		if !spec.IsLink() && (spec.Version == "" || spec.TargetPort != 0) {
			used[spec.Target()] = true
		}
	}
	for i, spec := range out {
		if spec.Version == "" {
			continue
		}
		if spec.IsLink() {
			return nil, userErr(400, "services (%s): a link cannot also run a published version; use either fromBox or version", spec.Name)
		}
		v, err := ResolveVersion(versions, spec.Name, spec.Version)
		if err != nil {
			return nil, err
		}
		out[i] = versionSpec(spec, v, used)
		used[out[i].Target()] = true
	}
	return out, nil
}

// versionSpec fills the resolved version into the spec: version id, image, targetPort (picked if not given), and a
// not-yet-started run (label and service name).
func versionSpec(spec ServiceSpec, v *Version, used map[int]bool) ServiceSpec {
	spec.Version, spec.Image = v.ID, v.Image
	if spec.TargetPort == 0 {
		spec.TargetPort = pickTargetPort(spec.Port, used)
	}
	spec.Run = &ServiceRun{Label: v.Label, EnvService: v.Service}
	return spec
}

// startVersions starts a background command once for each published version not yet started, after the box is
// ready (claimOnBox). A failure is only recorded in run and does not fail the claim.
func (s *Service) startVersions(ctx context.Context, b *Box) {
	for _, spec := range b.Services {
		if spec.Version == "" || spec.Run.started() {
			continue
		}
		s.startVersion(ctx, b, spec)
	}
}

// startVersion starts one version: when the box has an externalBaseUrl it first wires the name to box (otherwise
// the name goes to the external URL, not the container), then runs versionRunScript as a background command; the
// bgId and log path are recorded in the service's run.
func (s *Service) startVersion(ctx context.Context, b *Box, spec ServiceSpec) ServiceRun {
	run := ServiceRun{}
	if spec.Run != nil {
		run.Label, run.EnvService = spec.Run.Label, spec.Run.EnvService
	}
	what := run.EnvService + "@" + run.Label
	fail := func(format string, a ...any) ServiceRun {
		run.Error = fmt.Sprintf(format, a...)
		if err := s.store.SetServiceRun(ctx, b.ID, spec.Name, run); err != nil {
			log.Printf("[versions] record run of box %s %s: %v", b.ID, spec.Name, err)
		}
		return run
	}
	if b.ExternalBaseURL != "" {
		if _, err := s.boxd.Wire(ctx, b, b.BoxToken, spec.Name, "box", 0, 0, nil); err != nil {
			return fail("could not point %s at the box before starting %s: %v", spec.Name, what, err)
		}
	}
	script := versionRunScript(versionRun{Image: spec.Image, VersionID: spec.Version, Label: run.Label, EnvService: run.EnvService,
		Container: versionContainerName(spec.Name), TargetPort: spec.Target(), ContainerPort: spec.ContainerPort, Port: spec.Port, Env: spec.Env})
	note := "start published " + what
	res, err := s.boxd.Exec(ctx, b, b.BoxToken, ExecRequest{Cmd: script, Background: true, Note: note})
	if err != nil {
		return fail("could not start %s in the box: %v", what, err)
	}
	run.BgID, run.LogPath, run.StartedAt = res.BgID, res.LogPath, s.now().UTC().Format(time.RFC3339)
	if err := s.store.SetServiceRun(ctx, b.ID, spec.Name, run); err != nil {
		log.Printf("[versions] record run of box %s %s: %v", b.ID, spec.Name, err)
	}
	s.recordNow(ctx, b, eventFields{Kind: EventExec, Summary: note, Note: note})
	log.Printf("[versions] box %s: %s → %s (bg %s)", b.ID, spec.Name, spec.Image, res.BgID)
	return run
}

// VersionWireResult is the result of sandbox_wire {service, port, version}: the service as it is in the box; run begins at starting.
type VersionWireResult struct {
	Service ServiceView `json:"service"`
	Next    string      `json:"next"`
}

// WireVersion declares (or replaces) a service on a running box and starts its published version.
func (s *Service) WireVersion(ctx context.Context, b *Box, spec ServiceSpec) (VersionWireResult, error) {
	defer func() {
		s.recordNow(ctx, b, eventFields{Kind: EventWire, Summary: spec.Name, Detail: "version " + spec.Version})
	}()
	if err := s.ready(ctx, b); err != nil {
		return VersionWireResult{}, err
	}
	if spec.Port <= 0 {
		return VersionWireResult{}, userErr(400, "version goes with service and port: the name callers dial and the port they dial it on")
	}
	used := map[int]bool{}
	for _, other := range b.Services {
		switch {
		case other.Name == spec.Name && other.IsLink() && !slices.Contains(b.BoxdFeatures, FeatureTakeOver):
			return VersionWireResult{}, userErr(409, "%s is a link in this box, and box %s runs boxd %s, which cannot turn a link into a published version. "+
				"Start a new box that declares the version, or wire the link again with fromBox or fromPort", spec.Name, b.ID, b.BoxdVersion)
		case other.Name != spec.Name && !other.IsLink():
			used[other.Target()] = true
		}
	}
	explicit := spec.TargetPort != 0
	resolved, err := s.resolveVersions(ctx, b.TenantID, []ServiceSpec{spec})
	if err != nil {
		return VersionWireResult{}, err
	}
	spec = resolved[0]
	if !explicit {
		spec.TargetPort = pickTargetPort(spec.Port, used)
	}
	if err := validateService("service", spec); err != nil {
		return VersionWireResult{}, userErr(400, "%v", err)
	}
	if missing := MissingFeatures(RequiredFeatures([]ServiceSpec{spec}), b.BoxdFeatures); len(missing) > 0 {
		return VersionWireResult{}, userErr(409, "%v", &BoxdFeatureError{BoxID: b.ID, BoxdVersion: b.BoxdVersion, Missing: missing})
	}
	// Always use take-over when boxd supports it: if name:port is a link or an environment address, this version takes it over (the address stays the same).
	wire := s.boxd.Wire
	if slices.Contains(b.BoxdFeatures, FeatureTakeOver) {
		wire = func(ctx context.Context, b *Box, token, service, _ string, port, targetPort int, web *bool) (WireResult, error) {
			return s.boxd.WireTakeOver(ctx, b, token, service, port, targetPort, web)
		}
	}
	if _, err := wire(ctx, b, b.BoxToken, spec.Name, "", spec.Port, spec.TargetPort, nil); err != nil {
		return VersionWireResult{}, s.mapBoxdError(ctx, b, err)
	}
	if err := s.store.UpsertService(ctx, b.ID, spec); err != nil {
		return VersionWireResult{}, err
	}
	run := s.startVersion(ctx, b, spec)
	spec.Run = &run
	_ = s.store.Touch(ctx, b.ID)
	view := ServiceView{ServiceSpec: spec, Run: baseRunView(spec)}
	return VersionWireResult{Service: view, Next: "The version starts in the background: call sandbox_status until services[].run.state is running (failed shows the error and the log tail)."}, nil
}

// baseRunView is the run as known from the stored record alone (without asking the box): not started, failed to start, or starting.
func baseRunView(spec ServiceSpec) *ServiceRunView {
	if spec.Version == "" {
		return nil
	}
	v := &ServiceRunView{State: "not_started", Image: spec.Image, VersionID: spec.Version, Container: versionContainerName(spec.Name)}
	if spec.Run == nil {
		return v
	}
	v.Label, v.LogPath = spec.Run.Label, spec.Run.LogPath
	switch {
	case spec.Run.Error != "":
		v.State, v.Error = "failed", spec.Run.Error
	case spec.Run.BgID != "":
		v.State = "starting"
	}
	return v
}

// runViews asks the box how each published version is doing: starting while its background command still runs,
// failed if that failed (error is the last lines of the log); once it succeeded, the container decides: running if
// it is up, exited if gone or restarting. If the background command cannot be found (boxd restarted), only the
// container is checked.
func (s *Service) runViews(ctx context.Context, b *Box, act *ActivityReport) map[string]*ServiceRunView {
	out := map[string]*ServiceRunView{}
	for _, spec := range b.Services {
		v := baseRunView(spec)
		if v == nil {
			continue
		}
		out[spec.Name] = v
		if v.State != "starting" {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		st, err := s.boxd.Proc(pctx, b, b.BoxToken, spec.Run.BgID, ProcQuery{Tail: 4096})
		cancel()
		var be *BoxdError
		switch {
		case err == nil && st.Running:
			continue
		case err == nil && st.ExitCode != 0:
			v.State, v.Error = "failed", lastLines(st.LogTail, 25)
			continue
		case err != nil && !(errors.As(err, &be) && be.Status == 404):
			v.State = "unknown"
			continue
		}
		v.State = "exited"
		if act == nil {
			v.State = "running"
			continue
		}
		for _, c := range act.Containers {
			if c["name"] == v.Container {
				status, _ := c["status"].(string)
				if strings.HasPrefix(status, "Up") {
					v.State = "running"
				}
			}
		}
	}
	return out
}

// lastLines returns the last n lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
