package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

// iosInputBinary is where the device host keeps its input helper (same path as its iosinput package).
const iosInputBinary = "/usr/local/libexec/psbx/psbx-ios-input"

type iosInputResponse struct {
	Error string `json:"error"`
}
type iosInputPipe struct {
	mu      sync.Mutex
	serial  string
	cmd     *exec.Cmd
	input   io.WriteCloser
	replies chan iosInputResponse
	done    chan struct{}
	idle    *time.Timer
	used    time.Time
}

var liveIOSInput iosInputPipe

// Prepare size, SSH and HID before exposing the first interactive frame. While
// the screen is open, keep an idle broker ready so the next touch stays fast.
func prepareIOSInput(serial string) error {
	iosInputMu.Lock()
	defer iosInputMu.Unlock()
	if _, _, ok := iosSize(serial); !ok {
		return errors.New("iPhone screen size is unavailable")
	}
	liveIOSInput.mu.Lock()
	recent := liveIOSInput.cmd != nil && liveIOSInput.serial == serial && time.Since(liveIOSInput.used) < 15*time.Second
	liveIOSInput.mu.Unlock()
	if recent {
		return nil
	}
	return liveIOSInput.send(serial, []string{"prepare"})
}

func keepIOSInputWarm(ctx context.Context, serial string) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = prepareIOSInput(serial)
		}
	}
}

func (p *iosInputPipe) stopLocked() {
	if p.cmd == nil {
		return
	}
	close(p.done)
	_ = p.input.Close()
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	p.cmd = nil
	if p.idle != nil {
		p.idle.Stop()
	}
}
func (p *iosInputPipe) send(serial string, args []string) error {
	return p.sendWith(serial, args, func() *exec.Cmd { return psbxIOSInternal(nil, "xcrun", iosInputBinary, serial, "serve") })
}
func (p *iosInputPipe) sendWith(serial string, args []string, newCommand func() *exec.Cmd) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.serial != serial {
		p.stopLocked()
	}
	if p.cmd == nil {
		cmd := newCommand()
		in, e := cmd.StdinPipe()
		if e != nil {
			return e
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			in.Close()
			return e
		}
		if e = cmd.Start(); e != nil {
			in.Close()
			out.Close()
			return e
		}
		p.serial, p.cmd, p.input = serial, cmd, in
		p.replies = make(chan iosInputResponse, 1)
		p.done = make(chan struct{})
		replies, done := p.replies, p.done
		go func() {
			defer close(replies)
			d := json.NewDecoder(out)
			for {
				var r iosInputResponse
				if d.Decode(&r) != nil {
					return
				}
				select {
				case replies <- r:
				case <-done:
					return
				}
			}
		}()
	}
	p.used = time.Now()
	// Never retry after writing: the remote may have acted even if its reply was lost.
	if e := json.NewEncoder(p.input).Encode(struct {
		Verb string   `json:"verb"`
		Args []string `json:"args"`
	}{args[0], args[1:]}); e != nil {
		p.stopLocked()
		return fmt.Errorf("iOS input was not replayed: %w", e)
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case r, ok := <-p.replies:
		if !ok {
			p.stopLocked()
			return errors.New("iOS input channel closed; gesture was not replayed")
		}
		if r.Error != "" {
			p.stopLocked()
			return errors.New(r.Error)
		}
	case <-timer.C:
		p.stopLocked()
		return errors.New("iOS input timed out; gesture was not replayed")
	}
	if p.idle != nil {
		p.idle.Stop()
	}
	p.used = time.Now()
	p.idle = time.AfterFunc(60*time.Second, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if time.Since(p.used) >= 60*time.Second {
			p.stopLocked()
		}
	})
	return nil
}
