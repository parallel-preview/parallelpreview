// Package drafts runs the screen-draft renderer (render.py in this folder): the agent sends JSON in which every
// phone's screen is a piece of HTML, render.py checks it, shoots each screen with Chromium and pastes it into a
// hand-drawn phone frame, one PNG per board.
//
// render.py reads the JSON on stdin and writes the PNGs into the folder given as its argument; its last stdout line
// is JSON saying what it drew. Exit status 2 is a mistake in the input (the last stderr line says what, for the agent
// to fix); any other failure is the renderer's own.
package drafts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// RenderMax bounds one render: render.py shoots screens for at most 240 seconds (1.5 s more per screen,
	// shot_timeout), with time left to draw the frames and save.
	RenderMax = 5 * time.Minute
	// ImageMax is the largest PNG one board may be.
	ImageMax = 8 << 20
)

// Rect is where one phone or window sits on a board image.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Image is one drawn board.
type Image struct {
	Data   []byte
	Width  int
	Height int
	Phones []Rect
}

// Rendered is what the renderer drew, and what it could draw but the agent should know (a screen cut off, glyphs
// no font has).
type Rendered struct {
	Images   []Image
	Warnings []string
}

// InputError is a mistake in the draft itself; Message is for the agent that wrote it.
type InputError struct{ Message string }

func (e *InputError) Error() string { return e.Message }

// Renderer runs render.py.
type Renderer struct {
	// Script is the path of render.py; empty is DESIGN_RENDER_SCRIPT, else render.py next to the executable's
	// drafts folder (see DefaultScript).
	Script string
	// Python is the interpreter; empty is python3.
	Python string
	// Chrome is the Chromium render.py shoots with (DRAFT_CHROME); empty lets render.py find one.
	Chrome string
	// slots bounds how many renders run at once: each opens a Chromium (about 200 MB) and uses the CPU hard.
	slots chan struct{}
}

// New returns a Renderer that draws at most parallel drafts at once (at least one).
func New(script string, parallel int) *Renderer {
	return &Renderer{Script: script, slots: make(chan struct{}, max(parallel, 1))}
}

// DefaultScript is where render.py is: DESIGN_RENDER_SCRIPT, else /app/render/render.py (the server's image), else
// drafts/render.py under the current folder.
func DefaultScript() string {
	if s := os.Getenv("DESIGN_RENDER_SCRIPT"); s != "" {
		return s
	}
	for _, p := range []string{"/app/render/render.py", filepath.Join("drafts", "render.py")} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "/app/render/render.py"
}

// Render draws one draft. A mistake in the input comes back as *InputError.
func (r *Renderer) Render(ctx context.Context, input []byte) (*Rendered, error) {
	if r.slots == nil {
		r.slots = make(chan struct{}, 1)
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	dir, err := os.MkdirTemp("", "parallelpreview-draft-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, RenderMax)
	defer cancel()
	script := r.Script
	if script == "" {
		script = DefaultScript()
	}
	python := r.Python
	if python == "" {
		python = "python3"
	}
	// -I: the script's folder is not on the import path and PYTHON* variables are ignored
	cmd := exec.CommandContext(ctx, python, "-I", script, dir)
	cmd.Env = r.env()
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		msg := strings.TrimSpace(lastLine(stderr.String()))
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 && msg != "" {
			// render.py's paths start at spec.; the agent sends those fields at the top level
			return nil, &InputError{Message: strings.TrimPrefix(msg, "spec.")}
		}
		log.Printf("[drafts] render failed: %v: %s", err, strings.TrimSpace(stderr.String()))
		return nil, fmt.Errorf("render failed: %v", err)
	}
	var out struct {
		Images []struct {
			File   string  `json:"file"`
			Width  int     `json:"width"`
			Height int     `json:"height"`
			Phones [][]int `json:"phones"`
		} `json:"images"`
		MissingGlyphs string   `json:"missingGlyphs"`
		Warnings      []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(lastLine(stdout.String())), &out); err != nil {
		return nil, fmt.Errorf("render output: %v", err)
	}
	res := &Rendered{Warnings: out.Warnings}
	if m := strings.TrimSpace(out.MissingGlyphs); m != "" && m != "none" {
		res.Warnings = append(res.Warnings, MissingGlyphsWarning(m))
	}
	for _, img := range out.Images {
		data, err := os.ReadFile(filepath.Join(dir, filepath.Base(img.File)))
		if err != nil {
			return nil, err
		}
		if len(data) > ImageMax {
			return nil, fmt.Errorf("rendered image %s is %d bytes", img.File, len(data))
		}
		ri := Image{Data: data, Width: img.Width, Height: img.Height}
		for _, p := range img.Phones {
			if len(p) != 4 {
				return nil, fmt.Errorf("render output: phone rect %v is not [x, y, w, h]", p)
			}
			ri.Phones = append(ri.Phones, Rect{X: p[0], Y: p[1], W: p[2], H: p[3]})
		}
		res.Images = append(res.Images, ri)
	}
	return res, nil
}

// env is the renderer's whole environment: only what it needs, so none of the server's secrets reach it or the
// Chromium it opens (the HTML in a draft is written by any account's agent).
func (r *Renderer) env() []string {
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin", "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(), "LANG=C.UTF-8"}
	chrome := r.Chrome
	if chrome == "" {
		chrome = os.Getenv("DRAFT_CHROME")
	}
	if chrome != "" {
		env = append(env, "DRAFT_CHROME="+chrome)
	}
	return env
}

// MissingGlyphsWarning tells the agent some characters show as boxes: the renderer has no font for them, it is not
// a mistake in its text, and naming another font-family in CSS cannot help (only these fonts exist there).
func MissingGlyphsWarning(chars string) string {
	return "No font on the renderer has a glyph for " + chars + ": those characters show as boxes. " +
		"This is a renderer limit, not a mistake in your text. The renderer has only these fonts: " +
		"Iansui (handwriting, Traditional Chinese), Noto Sans TC, and Noto Sans CJK SC (Simplified/Traditional Chinese, Japanese, Korean); " +
		"there is no emoji font, and font-family names in your CSS cannot add one. " +
		"Replace those characters (emoji included) with ones these fonts have, or describe them in words, and draw again."
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}
