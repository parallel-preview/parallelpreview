package drafts

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeScript writes a stand-in for render.py and returns a Renderer that runs it.
func fakeScript(t *testing.T, body string) *Renderer {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "render.py")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	return New(path, 1)
}

func TestRenderReadsImagesAndWarnings(t *testing.T) {
	r := fakeScript(t, `import sys, json, os
out = sys.argv[1]
open(os.path.join(out, "1.png"), "wb").write(b"PNG")
print("log line")
print(json.dumps({"images": [{"file": "1.png", "width": 10, "height": 20, "phones": [[1, 2, 3, 4]]}], "missingGlyphs": "★", "warnings": ["cut off"]}))
`)
	res, err := r.Render(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || string(res.Images[0].Data) != "PNG" || res.Images[0].Phones[0] != (Rect{1, 2, 3, 4}) {
		t.Fatalf("images = %+v", res.Images)
	}
	if len(res.Warnings) != 2 || !strings.Contains(res.Warnings[1], "★") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

func TestRenderInputErrorAndEnv(t *testing.T) {
	r := fakeScript(t, `import sys, os
sys.stderr.write("noise\nspec.boards[0]: bad (secret=%s)\n" % os.environ.get("SECRET_FOR_TEST", ""))
sys.exit(2)
`)
	t.Setenv("SECRET_FOR_TEST", "leak")
	_, err := r.Render(context.Background(), []byte(`{}`))
	var ie *InputError
	if !errors.As(err, &ie) || ie.Message != "boards[0]: bad (secret=)" {
		t.Fatalf("err = %v", err)
	}
}

// haveChromium is whether render.py can find a Chromium to shoot the HTML screens with (its chrome_path).
func haveChromium() bool {
	if os.Getenv("DRAFT_CHROME") != "" {
		return true
	}
	if _, err := os.Stat("/usr/lib/chromium/chromium-headless-shell"); err == nil {
		return true
	}
	for _, name := range []string{"chromium-headless-shell", "chromium", "chromium-browser", "google-chrome", "chrome"} {
		if _, err := exec.LookPath(name); err == nil {
			return true
		}
	}
	return false
}

// The real render.py draws the examples (needs python3 with Pillow and fontTools, and Chromium for HTML screens).
func TestRenderPyDrawsTheExamples(t *testing.T) {
	if err := exec.Command("python3", "-c", "import PIL, fontTools").Run(); err != nil {
		t.Skip("python3 with Pillow and fontTools is not installed")
	}
	r := New("render.py", 1)
	if haveChromium() {
		input, err := os.ReadFile("examples/draft.json")
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Render(context.Background(), input)
		if err != nil {
			t.Fatalf("draft: %v", err)
		}
		if len(out.Images) == 0 {
			t.Fatal("draft: no images")
		}
		for _, img := range out.Images {
			if !strings.HasPrefix(string(img.Data), "\x89PNG") || img.Width < 600 || img.Height < 300 {
				t.Fatalf("draft: not a picture: %d bytes %dx%d", len(img.Data), img.Width, img.Height)
			}
			if len(img.Phones) == 0 {
				t.Fatalf("draft image without phone positions")
			}
			for _, p := range img.Phones {
				// a phone is 520x1240, a desktop window 1640x1000, plus the notes under it
				if p.X < 0 || p.Y < 0 || p.W < 500 || p.H < 1000 || p.X+p.W > img.Width || p.Y+p.H > img.Height {
					t.Fatalf("draft phone %+v outside the %dx%d image", p, img.Width, img.Height)
				}
			}
		}
	} else {
		t.Log("draft example skipped: its screens are HTML and Chromium is not installed")
	}
	// a misspelled field is fixed by the renderer, drawn, and named in warnings
	fixed, err := r.Render(context.Background(), []byte(`{"topic":"x","spec":{"boards":[{"title":"x","phones":[{"items":[{"type":"title","txt":"x"}]}]}]}}`))
	if err != nil || len(fixed.Images) != 1 || !strings.Contains(strings.Join(fixed.Warnings, " "), `"txt"`) {
		t.Fatalf("a misspelled field is fixed and named in warnings: %v %+v", err, fixed)
	}
	// an input mistake it cannot fix comes back for the agent, naming the field as the agent sent it (no spec.)
	_, err = r.Render(context.Background(), []byte(`{"topic":"x","spec":{"boards":[{"title":"x","phones":[{"items":[{"type":"header","text":"x"}]}]}]}}`))
	var ie *InputError
	if !errors.As(err, &ie) || !strings.Contains(ie.Message, `boards[0].phones[0].items[0].type: unknown item type "header"`) {
		t.Fatalf("a bad field should come back as an InputError naming it: %v", err)
	}
}
