package dockerhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var controlClient = &http.Client{Timeout: 10 * time.Second}

type controlReply struct {
	Unknown []string `json:"unknown"` // boxes the server does not know: remove them
}

// Register asks the server for this host's token (POST /internal/hosts with the server's internal token) and keeps
// it under Root, so the next start reuses it: the server answers a second registration of the same host with 409.
func Register(ctx context.Context, controlURL, internalToken, hostID, root string) (string, error) {
	path := filepath.Join(root, "host-"+hostID+".token")
	if b, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(bytes.TrimSpace(b)), nil
	}
	raw, _ := json.Marshal(map[string]string{"hostId": hostID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(controlURL, "/")+"/internal/hosts", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", internalToken)
	resp, err := controlClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("register host %s: HTTP %d %s", hostID, resp.StatusCode, bytes.TrimSpace(body))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", errors.New("register host: no token in the answer")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(out.Token+"\n"), 0o600); err != nil {
		return "", err
	}
	return out.Token, nil
}

func (s *Server) postControl(ctx context.Context, path string, body any) (controlReply, error) {
	var reply controlReply
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.cfg.ControlURL, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return reply, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	resp, err := controlClient.Do(req)
	if err != nil {
		return reply, err
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return reply, fmt.Errorf("%s: HTTP %d %s", path, resp.StatusCode, bytes.TrimSpace(text))
	}
	_ = json.Unmarshal(text, &reply)
	return reply, nil
}

// RunControlLoop reports to the server until it is accepted, then sends a heartbeat every HeartbeatEvery
// and removes the boxes the server says it does not know.
func (s *Server) RunControlLoop(ctx context.Context) {
	base := "/v1/internal/hosts/" + s.cfg.HostID
	for {
		rep, err := s.Report(ctx)
		if err == nil {
			_, err = s.postControl(ctx, base+"/report", rep)
		}
		if err == nil {
			log.Printf("[dockerhost] reported to the server as host %s (%s slots)", s.cfg.HostID, rep.Slots.Total)
			break
		}
		log.Printf("[dockerhost] report: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
	t := time.NewTicker(s.cfg.HeartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.heartbeatOnce(ctx)
	}
}

func (s *Server) heartbeatOnce(ctx context.Context) {
	rep, err := s.Report(ctx)
	if err != nil {
		log.Printf("[dockerhost] heartbeat report: %v", err)
		return
	}
	reply, err := s.postControl(ctx, "/v1/internal/hosts/"+s.cfg.HostID+"/heartbeat", rep)
	if err != nil {
		log.Printf("[dockerhost] heartbeat: %v", err)
		return
	}
	s.reapUnknown(ctx, rep.VMs, reply.Unknown)
}

// reapUnknown removes boxes the server does not know. Boxes younger than two minutes are spared: their
// provision may not have reached the server yet. A box another move holds is skipped until the next heartbeat.
func (s *Server) reapUnknown(ctx context.Context, vms []Slot, unknown []string) {
	if len(unknown) == 0 {
		return
	}
	set := map[string]bool{}
	for _, id := range unknown {
		set[id] = true
	}
	for _, vm := range vms {
		if !set[vm.VMID] || s.cfg.Now().Sub(vm.UpdatedAt) < 2*time.Minute {
			continue
		}
		if !s.mu.TryLock() {
			return
		}
		log.Printf("[dockerhost] the server does not know box %s; removing it", vm.VMID)
		if err := s.remove(ctx, vm.VMID); err != nil {
			log.Printf("[dockerhost] remove %s: %v", vm.VMID, err)
		}
		s.mu.Unlock()
	}
}
