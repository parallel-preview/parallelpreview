// Package dockerhost runs boxes as Docker containers. It serves the same host API the cloud's microVM hosts
// serve (GET /v1/host, POST /v1/boxes, freeze, thaw, delete, image pull), so the server places boxes on it
// without knowing what is underneath, and it reports to the server the same way (/v1/internal/hosts/{id}).
//
// What Docker cannot do is answered the way a host without that feature answers: there is no export to
// object storage, no cold snapshot, no fixed egress and no spot notice. Freezing pauses the container
// (its memory stays where it is); an idle box is stopped by the server's idle rules as usual.
package dockerhost

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Size is a box size in slots (0.5, 1, 2, 4). A slot is 2 CPUs and 4 GiB (Config.SlotCPUs, SlotMemMiB).
type Size float64

func (s Size) String() string { return strconv.FormatFloat(float64(s), 'f', -1, 64) }

// slotsFor is how many slots a machine holds: the fewer of what its CPUs and its memory allow, in halves (the smallest
// box is half a slot), at least one. Memory rounds to the nearest half, because a machine sold as 8 GB reports a little less.
// Unknown memory (0) leaves it to the CPUs.
func slotsFor(cpus, memMiB int, slotCPUs float64, slotMemMiB int) Size {
	slots := math.Inf(1)
	if slotCPUs > 0 {
		slots = math.Floor(float64(cpus)/slotCPUs*2) / 2
	}
	if memMiB > 0 && slotMemMiB > 0 {
		slots = min(slots, math.Round(float64(memMiB)/float64(slotMemMiB)*2)/2)
	}
	if math.IsInf(slots, 1) {
		slots = float64(cpus / 2)
	}
	return Size(max(1, slots))
}

// machineMemMiB is the memory of the machine Docker runs on (on Mac and Windows, Docker Desktop's), 0 when it cannot be read.
func machineMemMiB() int {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var kib int
	if _, err := fmt.Sscanf(string(raw), "MemTotal: %d kB", &kib); err != nil {
		return 0
	}
	return kib / 1024
}

// DefaultSizes are the sizes the server offers.
var DefaultSizes = []Size{0.5, 1, 2, 4}

var idRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

type Config struct {
	HostID string
	// Token is what the server sends as Bearer when it calls this host, and what this host sends when it reports.
	Token string
	// ImageID is the server's name for the box image (its MICROVM image id); Image is the Docker image it maps to.
	ImageID string
	Image   string
	// Slots is how many slots this machine offers. Zero: what its CPUs and memory hold, at least one.
	Slots Size
	Sizes []Size
	// Address is where the server dials this host.
	Address string
	// Network is the Docker network boxes join. The server is on it too and dials a box by its container name,
	// so no box port is published on this machine.
	Network string
	// Root keeps this host's token.
	Root string
	// BoxdPort and ScenePort are boxd's ports inside the container.
	BoxdPort  int
	ScenePort int
	// SlotCPUs and SlotMemMiB are what one slot gets (default 2 and 4096). Zero CPU or memory leaves the container unlimited.
	SlotCPUs   float64
	SlotMemMiB int
	// RunArgs are extra docker run arguments (before the image), e.g. --runtime=sysbox-runc.
	RunArgs []string
	// BoxEnv is extra environment for boxd ("KEY=value"), e.g. SBX_APP_ORIGINS, the app's address boxes let embed them.
	BoxEnv []string
	// ControlURL is where the server listens, for reports and heartbeats.
	ControlURL     string
	HeartbeatEvery time.Duration
	// BootWait is how long provisioning waits for boxd to answer (default 60s; negative: not at all).
	BootWait time.Duration
	Now      func() time.Time
}

func (c *Config) defaults() {
	if c.HostID == "" {
		c.HostID = "local"
	}
	if c.ImageID == "" {
		c.ImageID = "local"
	}
	if c.Image == "" {
		c.Image = "parallelpreview/box:latest"
	}
	if len(c.Sizes) == 0 {
		c.Sizes = DefaultSizes
	}
	if c.Address == "" {
		c.Address = "127.0.0.1"
	}
	if c.BoxdPort == 0 {
		c.BoxdPort = 9095
	}
	if c.ScenePort == 0 {
		c.ScenePort = 80
	}
	if c.SlotCPUs == 0 {
		c.SlotCPUs = 2
	}
	if c.SlotMemMiB == 0 {
		c.SlotMemMiB = 4096
	}
	if c.Slots <= 0 {
		c.Slots = slotsFor(runtime.NumCPU(), machineMemMiB(), c.SlotCPUs, c.SlotMemMiB)
	}
	if c.HeartbeatEvery == 0 {
		c.HeartbeatEvery = 15 * time.Second
	}
	if c.BootWait == 0 {
		c.BootWait = 60 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

type Server struct {
	cfg    Config
	docker Runner
	// owner marks this host's boxes: a digest of its token, which every install makes for itself and keeps.
	owner string
	// mu serialises the moves that change what runs (provision, thaw, delete), so two boxes never take the same room.
	mu     sync.Mutex
	pullMu sync.Mutex
	pull   *pullJob
}

type pullJob struct {
	running bool
	err     string
}

func New(cfg Config, docker Runner) *Server {
	cfg.defaults()
	if docker == nil {
		docker = CLI{}
	}
	sum := sha256.Sum256([]byte(cfg.Token))
	return &Server{cfg: cfg, docker: docker, owner: hex.EncodeToString(sum[:6])}
}

func (s *Server) Config() Config { return s.cfg }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/host", s.auth(s.handleHost))
	mux.HandleFunc("POST /v1/boxes", s.auth(s.handleProvision))
	mux.HandleFunc("GET /v1/boxes/{id}", s.auth(s.handleGet))
	mux.HandleFunc("POST /v1/boxes/{id}/freeze", s.auth(s.handleFreeze))
	mux.HandleFunc("POST /v1/boxes/{id}/thaw", s.auth(s.handleThaw))
	mux.HandleFunc("POST /v1/boxes/{id}/export", s.auth(s.handleExport))
	mux.HandleFunc("POST /v1/boxes/{id}/coldsnap", s.auth(notSupported))
	mux.HandleFunc("POST /v1/boxes/{id}/interrupt", s.auth(notSupported))
	mux.HandleFunc("PUT /v1/boxes/{id}/egress", s.auth(notSupported))
	mux.HandleFunc("DELETE /v1/boxes/{id}/egress", s.auth(notSupported))
	mux.HandleFunc("DELETE /v1/boxes/{id}", s.auth(s.handleDelete))
	mux.HandleFunc("POST /v1/images/{id}/pull", s.auth(s.handlePull))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]any{"ok": true}) })
	return mux
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if s.cfg.Token == "" || !strings.HasPrefix(h, "Bearer ") ||
			subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, "Bearer ")), []byte(s.cfg.Token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// notSupported answers the routes for features this host does not report (coldSnapshot, spotRescue, egressProxy).
// The server checks a host's features before calling them, so only a hand-made call lands here.
func notSupported(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_supported", "reason": "a Docker host has no such feature"})
}

// ---- the host's report ----

type Endpoint struct {
	IP        string `json:"ip"`
	BoxdPort  int    `json:"boxdPort"`
	ScenePort int    `json:"scenePort"`
}

// Slot is one box, as the microVM host reports it.
type Slot struct {
	Slot             int       `json:"slot"`
	VMID             string    `json:"vmId"`
	ImageID          string    `json:"imageId"`
	State            string    `json:"state"`
	Size             Size      `json:"size"`
	VMSize           Size      `json:"vmSize"`
	Endpoint         Endpoint  `json:"endpoint"`
	UpdatedAt        time.Time `json:"updatedAt"`
	FirecrackerAlive bool      `json:"firecrackerAlive"`
}

type ImageInfo struct {
	ImageID     string `json:"imageId"`
	GoldenReady bool   `json:"goldenReady"`
	GoldenSizes []Size `json:"goldenSizes,omitempty"`
	Pulling     bool   `json:"pulling"`
	LastError   string `json:"lastError,omitempty"`
}

type SlotCounts struct {
	Total  Size `json:"total"`
	Used   Size `json:"used"`
	Frozen Size `json:"frozen"`
	Parked Size `json:"parked"`
	Burst  Size `json:"burst"`
	Free   Size `json:"free"`
}

type DiskInfo struct {
	FreeBytes  int64 `json:"freeBytes"`
	TotalBytes int64 `json:"totalBytes"`
}

type VMSpec struct {
	VCPUs  int `json:"vcpus"`
	MemMiB int `json:"memMib"`
}

// HostReport is GET /v1/host, and the body of reports and heartbeats.
type HostReport struct {
	HostID       string      `json:"hostId"`
	InstanceID   string      `json:"instanceId"`
	InstanceType string      `json:"instanceType"`
	AZ           string      `json:"az"`
	IP           string      `json:"ip"`
	Kernel       string      `json:"kernel"`
	VM           VMSpec      `json:"vm"`
	Slots        SlotCounts  `json:"slots"`
	Images       []ImageInfo `json:"images"`
	Disk         DiskInfo    `json:"disk"`
	VMs          []Slot      `json:"vms"`
	Draining     bool        `json:"draining"`
	// Features is empty: none of the microVM host's extras (parkFrozen, exportFrozen, coldSnapshot, ...) exist here.
	Features []string `json:"features"`
	At       string   `json:"at"`
}

// InstanceType is what this host reports as its machine type.
const InstanceType = "docker"

func (s *Server) slotOf(c container) Slot {
	st := Slot{
		Slot: c.slot(), VMID: c.boxID(), ImageID: c.Config.Labels[labelImage], Size: c.size(), VMSize: c.size(),
		UpdatedAt: c.createdAt(), FirecrackerAlive: c.State.Running || c.State.Paused,
	}
	switch {
	case c.State.Paused:
		st.State = "frozen"
	case c.State.Running:
		st.State = "running"
	default:
		// Exited or dead: the server sees the box as gone (firecrackerAlive false) and ends it.
		st.State = "stopped"
	}
	st.Endpoint = Endpoint{IP: containerName(c.boxID()), BoxdPort: s.cfg.BoxdPort, ScenePort: s.cfg.ScenePort}
	return st
}

func (s *Server) Report(ctx context.Context) (HostReport, error) {
	cs, err := listBoxes(ctx, s.docker, s.owner)
	if err != nil {
		return HostReport{}, err
	}
	counts := SlotCounts{Total: s.cfg.Slots}
	vms := []Slot{}
	for _, c := range cs {
		sl := s.slotOf(c)
		switch sl.State {
		case "frozen":
			counts.Frozen += sl.Size
		case "running":
			counts.Used += sl.Size
		}
		vms = append(vms, sl)
	}
	counts.Free = max(0, counts.Total-counts.Used-counts.Frozen)
	img := ImageInfo{ImageID: s.cfg.ImageID}
	if imageExists(ctx, s.docker, s.cfg.Image) {
		img.GoldenReady = true
		img.GoldenSizes = append([]Size{}, s.cfg.Sizes...)
	}
	s.pullMu.Lock()
	if s.pull != nil {
		img.Pulling, img.LastError = s.pull.running, s.pull.err
	}
	s.pullMu.Unlock()
	return HostReport{
		HostID: s.cfg.HostID, InstanceID: s.cfg.HostID, InstanceType: InstanceType, AZ: "local", IP: s.cfg.Address,
		Kernel: runtime.GOOS, VM: VMSpec{VCPUs: int(s.cfg.SlotCPUs), MemMiB: s.cfg.SlotMemMiB},
		Slots: counts, Images: []ImageInfo{img}, Disk: diskInfo(s.root()), VMs: vms, Features: []string{},
		At: s.cfg.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (s *Server) handleHost(w http.ResponseWriter, r *http.Request) {
	rep, err := s.Report(r.Context())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, rep)
}

// ---- boxes ----

type provisionRequest struct {
	BoxID    string   `json:"boxId"`
	ImageID  string   `json:"imageId"`
	Size     Size     `json:"size"`
	UserData string   `json:"userData"` // base64 JSON: controlUrl, boxId, bootToken
	Evict    []string `json:"evict"`
	Cold     string   `json:"cold"`
}

// ProvisionResult is what POST /v1/boxes and thaw return.
type ProvisionResult struct {
	Slot     int      `json:"slot"`
	VMID     string   `json:"vmId"`
	ImageID  string   `json:"imageId"`
	Endpoint Endpoint `json:"endpoint"`
	State    string   `json:"state"`
}

var errNoCapacity = errors.New("no_capacity")

func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	var req provisionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, fmt.Errorf("body: %w", err))
		return
	}
	if !idRe.MatchString(req.BoxID) || !idRe.MatchString(req.ImageID) {
		writeErr(w, 400, errors.New("boxId and imageId are letters, digits and -, at most 64"))
		return
	}
	ud, err := base64.StdEncoding.DecodeString(req.UserData)
	if err != nil || !json.Valid(ud) {
		writeErr(w, 400, errors.New("userData must be base64 JSON"))
		return
	}
	size := req.Size
	if size <= 0 {
		size = 1
	}
	if !slices.Contains(s.cfg.Sizes, size) {
		writeErr(w, 400, fmt.Errorf("size must be one of %v", s.cfg.Sizes))
		return
	}
	if req.Cold != "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_supported", "reason": "no cold snapshots on a Docker host"})
		return
	}
	if req.ImageID != s.cfg.ImageID || !imageExists(r.Context(), s.docker, s.cfg.Image) {
		if req.ImageID == s.cfg.ImageID {
			s.startPull()
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "golden_not_ready", "imageId": req.ImageID})
		return
	}
	res, err := s.provision(r.Context(), req.BoxID, size, ud, req.Evict)
	switch {
	case errors.Is(err, errNoCapacity):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no_capacity"})
	case errors.Is(err, errBoxExists):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "box_exists", "boxId": req.BoxID})
	case err != nil:
		writeErr(w, 500, err)
	default:
		writeJSON(w, 200, res)
	}
}

var errBoxExists = errors.New("box_exists")

func containerName(boxID string) string { return "ppbox-" + boxID }
func volumeName(boxID string) string    { return "ppbox-" + boxID + "-work" }

func (s *Server) root() string {
	if s.cfg.Root != "" {
		return s.cfg.Root
	}
	return filepath.Join(os.TempDir(), "parallelpreview-dockerhost")
}

func (s *Server) provision(ctx context.Context, boxID string, size Size, userData []byte, evict []string) (*ProvisionResult, error) {
	// The container outlives the server's request: a caller that gives up must not leave half a box behind.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, err := listBoxes(ctx, s.docker, s.owner)
	if err != nil {
		return nil, err
	}
	for _, id := range evict {
		if id == boxID || !idRe.MatchString(id) {
			continue
		}
		if i := slices.IndexFunc(cs, func(c container) bool { return c.boxID() == id }); i >= 0 {
			if err := s.remove(ctx, id); err != nil {
				log.Printf("[dockerhost] evict %s: %v", id, err)
				continue
			}
			cs = slices.Delete(cs, i, i+1)
		}
	}
	var used Size
	taken := map[int]bool{}
	for _, c := range cs {
		if c.boxID() == boxID {
			return nil, errBoxExists
		}
		if c.State.Running || c.State.Paused {
			used += c.size()
		}
		taken[c.slot()] = true
	}
	if used+size > s.cfg.Slots {
		return nil, errNoCapacity
	}
	slot := 0
	for taken[slot] {
		slot++
	}
	args := s.runArgs(boxID, size, slot, userData)
	if _, err := s.docker.Docker(ctx, args...); err != nil {
		_, _ = s.docker.Docker(ctx, "rm", "-f", "-v", containerName(boxID))
		_, _ = s.docker.Docker(ctx, "volume", "rm", "-f", volumeName(boxID))
		return nil, err
	}
	got, err := inspect(ctx, s.docker, containerName(boxID))
	if err != nil || len(got) == 0 {
		return nil, fmt.Errorf("box %s started but docker inspect failed: %v", boxID, err)
	}
	sl := s.slotOf(got[0])
	s.waitBoxd(ctx, boxID)
	log.Printf("[dockerhost] box %s on slot %d (%s slots) ready", boxID, slot, size)
	return &ProvisionResult{Slot: sl.Slot, VMID: boxID, ImageID: s.cfg.ImageID, Endpoint: sl.Endpoint, State: sl.State}, nil
}

// runArgs is the docker run command line for one box. boxd needs NET_ADMIN for its name wiring (ip, iptables);
// the box's /work is a named volume so it survives a pause, a restart of Docker and of this host.
func (s *Server) runArgs(boxID string, size Size, slot int, userData []byte) []string {
	args := []string{"run", "-d",
		"--name", containerName(boxID), "--hostname", boxID,
		"--label", labelBox + "=" + boxID,
		"--label", labelOwner + "=" + s.owner,
		"--label", labelSize + "=" + size.String(),
		"--label", labelImage + "=" + s.cfg.ImageID,
		"--label", labelSlot + "=" + strconv.Itoa(slot),
		"--cap-add", "NET_ADMIN",
		"--restart", "unless-stopped",
		"--shm-size", "1g",
		"-v", volumeName(boxID) + ":/work",
		"-e", "PP_USER_DATA=" + base64.StdEncoding.EncodeToString(userData),
		"-e", "PP_BOX_SIZE=" + size.String(),
	}
	if s.cfg.SlotCPUs > 0 {
		// Docker refuses more CPUs than the machine has.
		cpus := min(s.cfg.SlotCPUs*float64(size), float64(runtime.NumCPU()))
		args = append(args, "--cpus", strconv.FormatFloat(cpus, 'f', -1, 64))
	}
	if s.cfg.SlotMemMiB > 0 {
		args = append(args, "--memory", fmt.Sprintf("%dm", int(float64(s.cfg.SlotMemMiB)*float64(size))))
	}
	if s.cfg.Network != "" {
		args = append(args, "--network", s.cfg.Network)
	}
	for _, kv := range s.cfg.BoxEnv {
		args = append(args, "-e", kv)
	}
	args = append(args, s.cfg.RunArgs...)
	return append(args, s.cfg.Image)
}

// waitBoxd waits until boxd answers inside the box, as a microVM host returns only once the guest is up.
// A box that is slow to come up is still returned: the server waits for its claim anyway.
func (s *Server) waitBoxd(ctx context.Context, boxID string) {
	if s.cfg.BootWait < 0 {
		return
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/health", s.cfg.BoxdPort)
	deadline := time.Now().Add(s.cfg.BootWait)
	for time.Now().Before(deadline) {
		if _, err := s.docker.Docker(ctx, "exec", containerName(boxID), "curl", "-sS", "-o", "/dev/null", "-m", "2", url); err == nil { // any answer will do: before its claim boxd refuses callers
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// Check says what is missing before the host reports itself: a Docker that answers and the boxes' network.
func (s *Server) Check(ctx context.Context) error {
	if _, err := s.docker.Docker(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("Docker does not answer (is its socket mounted at /var/run/docker.sock?): %w", err)
	}
	if s.cfg.Network != "" {
		if _, err := s.docker.Docker(ctx, "network", "inspect", "--format", "{{.Id}}", s.cfg.Network); err != nil {
			return fmt.Errorf("the boxes' network: %w", err)
		}
	}
	return nil
}

func (s *Server) find(ctx context.Context, boxID string) (container, bool, error) {
	if !idRe.MatchString(boxID) {
		return container{}, false, nil
	}
	cs, err := listBoxes(ctx, s.docker, s.owner)
	if err != nil {
		return container{}, false, err
	}
	for _, c := range cs {
		if c.boxID() == boxID {
			return c, true, nil
		}
	}
	return container{}, false, nil
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	c, ok, err := s.find(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "box_not_found"})
		return
	}
	writeJSON(w, 200, s.slotOf(c))
}

// handleFreeze pauses the container: its processes stop where they are and its memory stays.
func (s *Server) handleFreeze(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok, err := s.find(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "box_not_found"})
		return
	}
	if !c.State.Paused {
		if !c.State.Running {
			writeErr(w, http.StatusConflict, fmt.Errorf("box %s is %s, not running", id, c.State.Status))
			return
		}
		if _, err := s.docker.Docker(context.WithoutCancel(r.Context()), "pause", containerName(id)); err != nil {
			writeErr(w, 500, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"vmId": id, "state": "frozen"})
}

// handleThaw unpauses a frozen box (or starts one Docker stopped) and returns its endpoint.
func (s *Server) handleThaw(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Source string `json:"source"`
	}
	if r.ContentLength != 0 {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	}
	if body.Source != "" {
		// Importing from object storage is the exportFrozen feature, which this host does not report.
		writeJSON(w, http.StatusConflict, map[string]string{"error": "incompatible", "reason": "a Docker host imports no exported boxes"})
		return
	}
	ctx := context.WithoutCancel(r.Context())
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok, err := s.find(ctx, id)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "box_not_found"})
		return
	}
	switch {
	case c.State.Paused:
		_, err = s.docker.Docker(ctx, "unpause", containerName(id))
	case !c.State.Running:
		_, err = s.docker.Docker(ctx, "start", containerName(id))
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	got, err := inspect(ctx, s.docker, containerName(id))
	if err != nil || len(got) == 0 {
		writeErr(w, 500, fmt.Errorf("inspect %s after thaw: %v", id, err))
		return
	}
	sl := s.slotOf(got[0])
	writeJSON(w, 200, ProvisionResult{Slot: sl.Slot, VMID: id, ImageID: sl.ImageID, Endpoint: sl.Endpoint, State: sl.State})
}

// handleExport: a Docker host keeps no parked copies to send anywhere.
func (s *Server) handleExport(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": "not_parked"})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := context.WithoutCancel(r.Context())
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok, err := s.find(ctx, id)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "box_not_found"})
		return
	}
	if err := s.remove(ctx, id); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"vmId": id, "state": "terminated"})
}

// remove deletes a box's container and its /work volume. Callers hold s.mu.
func (s *Server) remove(ctx context.Context, boxID string) error {
	if _, err := s.docker.Docker(ctx, "rm", "-f", "-v", containerName(boxID)); err != nil {
		return err
	}
	if _, err := s.docker.Docker(ctx, "volume", "rm", "-f", volumeName(boxID)); err != nil {
		log.Printf("[dockerhost] remove volume of %s: %v", boxID, err)
	}
	return nil
}

// ---- image ----

func (s *Server) handlePull(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id != s.cfg.ImageID {
		writeErr(w, 400, fmt.Errorf("this host serves image %s only", s.cfg.ImageID))
		return
	}
	state := "already_pulling"
	if imageExists(r.Context(), s.docker, s.cfg.Image) {
		state = "ready"
	} else if s.startPull() {
		state = "pulling"
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": state, "imageId": id})
}

// startPull pulls the box image in the background; it returns false when a pull is already running.
func (s *Server) startPull() bool {
	s.pullMu.Lock()
	if s.pull != nil && s.pull.running {
		s.pullMu.Unlock()
		return false
	}
	job := &pullJob{running: true}
	s.pull = job
	s.pullMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_, err := s.docker.Docker(ctx, "pull", s.cfg.Image)
		s.pullMu.Lock()
		job.running = false
		if err != nil {
			job.err = err.Error()
			log.Printf("[dockerhost] pull %s: %v", s.cfg.Image, err)
		}
		s.pullMu.Unlock()
	}()
	return true
}
