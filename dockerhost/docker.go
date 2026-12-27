package dockerhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Labels every box container carries, so the host can rebuild its state from Docker alone after a restart.
const (
	labelBox   = "parallelpreview.box"
	labelOwner = "parallelpreview.owner"
	labelSize  = "parallelpreview.size"
	labelImage = "parallelpreview.image"
	labelSlot  = "parallelpreview.slot"
)

// Runner runs the docker CLI. Tests swap it for a fake.
type Runner interface {
	Docker(ctx context.Context, args ...string) ([]byte, error)
}

// CLI runs the docker binary found on PATH (or Path).
type CLI struct{ Path string }

func (c CLI) Docker(ctx context.Context, args ...string) ([]byte, error) {
	bin := c.Path
	if bin == "" {
		bin = "docker"
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("docker %s: %w: %s", firstArg(args), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// container is the part of docker inspect the host reads.
type container struct {
	ID      string `json:"Id"`
	Created string `json:"Created"`
	State   struct {
		Status  string `json:"Status"` // created, running, paused, restarting, exited, dead
		Running bool   `json:"Running"`
		Paused  bool   `json:"Paused"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func (c container) boxID() string { return c.Config.Labels[labelBox] }

func (c container) size() Size {
	f, err := strconv.ParseFloat(c.Config.Labels[labelSize], 64)
	if err != nil || f <= 0 {
		return 1
	}
	return Size(f)
}

func (c container) slot() int {
	n, err := strconv.Atoi(c.Config.Labels[labelSlot])
	if err != nil {
		return 0
	}
	return n
}

func (c container) createdAt() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, c.Created)
	return t
}

// listBoxes returns every container this host started, running or not. Two ParallelPreviews can share one Docker:
// each sees and removes only the boxes that carry its own owner label.
func listBoxes(ctx context.Context, r Runner, owner string) ([]container, error) {
	out, err := r.Docker(ctx, "ps", "-a", "-q", "--no-trunc", "--filter", "label="+labelOwner+"="+owner)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	return inspect(ctx, r, ids...)
}

func inspect(ctx context.Context, r Runner, ids ...string) ([]container, error) {
	out, err := r.Docker(ctx, append([]string{"inspect", "--type", "container"}, ids...)...)
	if err != nil {
		// A container removed between ps and inspect makes the whole call fail; ask again one by one.
		if len(ids) == 1 {
			return nil, err
		}
		var all []container
		for _, id := range ids {
			if cs, err := inspect(ctx, r, id); err == nil {
				all = append(all, cs...)
			}
		}
		return all, nil
	}
	var cs []container
	if err := json.Unmarshal(out, &cs); err != nil {
		return nil, fmt.Errorf("docker inspect output: %w", err)
	}
	return cs, nil
}

func imageExists(ctx context.Context, r Runner, image string) bool {
	_, err := r.Docker(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	return err == nil
}
