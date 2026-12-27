package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/parallel-preview/parallelpreview/adapter"
	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/lang"
	"github.com/parallel-preview/parallelpreview/twin"
	"github.com/parallel-preview/parallelpreview/twin/screen"
)

// twin runs the review twin, and optionally AI testers, on one web address with your own model key and your local
// Chrome: no account, no server, no box. The twin's persona is learned from this computer (the review reports you sent
// and what you typed to Claude Code and Codex) and kept in ~/.parallelpreview/twin/profile.json.
// Nothing leaves this computer except the model calls, which go to the provider of the key you gave.

func init() {
	register("twin", "your review twin uses a web page as you would and lists what you would want changed", runTwin)
}

// twinScreens is how many testers use the page at the same time, each in a browser of its own; the others wait their turn.
const twinScreens = 6

type twinOptions struct {
	url, goal, what, lang, out, dataDir string
	desktop, noLearn, forget            bool
	days, testers                       int
}

func runTwin(args []string) error {
	fs := flag.NewFlagSet("twin", flag.ContinueOnError)
	var o twinOptions
	fs.StringVar(&o.goal, "goal", "", "what the product is for (helps it judge)")
	fs.StringVar(&o.what, "what", "", "what this version is meant to do")
	fs.StringVar(&o.lang, "lang", "", "language it writes in: en, zh-Hant, ja, ko, vi (default from $LANG)")
	fs.StringVar(&o.out, "out", "", "folder for the report and screenshots (default ./parallelpreview-twin/<time>)")
	fs.StringVar(&o.dataDir, "data", defaultTwinDataDir(), "where the persona is kept")
	fs.BoolVar(&o.desktop, "desktop", false, "use a 1280x800 desktop instead of a phone")
	fs.BoolVar(&o.noLearn, "no-learn", false, "do not read this computer's history; use the persona as it is")
	fs.BoolVar(&o.forget, "forget", false, "delete the learned persona and exit")
	fs.IntVar(&o.days, "days", 90, "how far back to read conversations when learning")
	fs.IntVar(&o.testers, "testers", 0, "also send this many AI testers (made-up users) to the page")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: parallelpreview twin [flags] <url>\n\n"+
			"Your review twin opens the page in a headless Chrome, uses it the way you review your AI's work, and lists\n"+
			"what you would want changed. Needs ANTHROPIC_API_KEY or OPENAI_API_KEY; nothing else leaves this computer.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(args, fs)); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	profilePath := filepath.Join(o.dataDir, "profile.json")
	if o.forget {
		if err := os.Remove(profilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Println("Deleted the review twin's persona:", profilePath)
		return nil
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("give one web address")
	}
	o.url = fs.Arg(0)
	if !strings.HasPrefix(o.url, "http://") && !strings.HasPrefix(o.url, "https://") {
		o.url = "https://" + o.url
	}
	if o.lang == "" {
		o.lang = lang.Or(os.Getenv("LANG"), "en")
	} else {
		o.lang = lang.Or(o.lang, "en")
	}
	client := ai.FromEnv(os.Getenv)
	if client == nil {
		return errors.New("set ANTHROPIC_API_KEY or OPENAI_API_KEY: the twin calls the model with your own key")
	}
	if o.out == "" {
		o.out = filepath.Join("parallelpreview-twin", time.Now().Format("20060102-150405"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	profile, err := loadProfile(profilePath)
	if err != nil {
		return err
	}
	var material []localItem
	if !o.noLearn {
		fmt.Fprintln(os.Stderr, "Reading what you said about your AIs' work on this computer…")
		if material, err = scanThisComputer(ctx, o.days); err != nil {
			fmt.Fprintf(os.Stderr, "  skipped: %v\n", err)
		} else {
			n, err := profile.Learn(ctx, client, "", o.lang, materials(material))
			if err != nil {
				return fmt.Errorf("learn the persona: %w", err)
			}
			if n > 0 {
				if err := saveProfile(profilePath, profile); err != nil {
					return err
				}
			}
			fmt.Fprintf(os.Stderr, "  read %d new pieces; the persona has %d lines (%s)\n", n, len(profile.Rules), profilePath)
		}
	}
	brief := twin.Brief{Rules: profile.Rules, Goal: o.goal, What: o.what, Line: lineHere(material)}
	brief.Usual, brief.Most = profile.PointsPerReport()
	if brief.Goal == "" {
		brief.Goal = "(not given: work it out from the page and from what the person said below)"
	}
	if brief.What == "" {
		brief.What = "(not given)"
	}

	mgr := &screen.Manager{Max: twinScreens}
	defer mgr.CloseAll()
	engine := &twin.Engine{AI: client, Screen: mgr, Shots: twin.DirShots{Dir: o.out}}
	var results []twinResult
	var mu sync.Mutex
	var wg sync.WaitGroup
	places := make(chan struct{}, twinScreens)
	start := func(name string, t twin.Test) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			places <- struct{}{}
			defer func() { <-places }()
			t.OnStep = func(steps []twin.Step, _ []twin.Finding) {
				last := steps[len(steps)-1]
				fmt.Fprintf(os.Stderr, "  [%s] %d. %s\n", name, last.N, last.Title)
			}
			steps, findings, err := engine.Run(ctx, t)
			mu.Lock()
			results = append(results, twinResult{name, steps, findings, err})
			mu.Unlock()
		}()
	}
	who, b := twin.TwinPrompt(brief)
	fmt.Fprintf(os.Stderr, "Your review twin is using %s…\n", o.url)
	start("twin", twin.Test{ScreenID: twin.ScreenID("twin", fmt.Sprint(time.Now().UnixNano())), URL: o.url, Desktop: o.desktop, Lang: o.lang,
		Model: twin.TwinModel, Action: twin.TwinAction, Who: who, Brief: b, Owner: true, Shots: "twin"})
	if o.testers > 0 {
		people, err := twin.People(ctx, client, "", o.lang, brief.Goal, brief.What, 0, o.testers)
		if err != nil {
			return fmt.Errorf("make up AI testers: %w", err)
		}
		for i, p := range people {
			who, b := twin.TesterPrompt(p)
			name := fmt.Sprintf("tester %d: %s", i+1, p.Title)
			fmt.Fprintf(os.Stderr, "AI %s is using it (%s)…\n", name, p.Model)
			start(name, twin.Test{ScreenID: twin.ScreenID("ai", fmt.Sprintf("%d-%d", i, time.Now().UnixNano())), URL: o.url, Desktop: o.desktop, Lang: o.lang,
				Model: p.Model, Action: twin.TesterAction, Who: who, Brief: b, Shots: fmt.Sprintf("tester%d", i+1)})
		}
	}
	wg.Wait()
	sort.SliceStable(results, func(i, j int) bool { return results[i].name == "twin" && results[j].name != "twin" })

	var report strings.Builder
	fmt.Fprintf(&report, "# What to change: %s\n\n", o.url)
	failed := 0
	for _, r := range results {
		fmt.Fprintf(&report, "## %s\n\n", strings.ToUpper(r.name[:1])+r.name[1:])
		if r.err != nil {
			failed++
			fmt.Fprintf(&report, "Stopped: %v\n\n", r.err)
		}
		if len(r.findings) == 0 && r.err == nil {
			report.WriteString("Nothing to change.\n\n")
		}
		for i, f := range r.findings {
			fmt.Fprintf(&report, "%d. %s (step %d, %s)\n", i+1, f.Text, f.Step, filepath.Base(f.ImageKey))
		}
		report.WriteString("\nHow it tested:\n\n")
		for _, s := range r.steps {
			fmt.Fprintf(&report, "%d. **%s** — %s (%s)\n", s.N, s.Title, s.Text, filepath.Base(s.ImageKey))
		}
		report.WriteString("\n")
	}
	if err := os.MkdirAll(o.out, 0o755); err != nil {
		return err
	}
	reportPath := filepath.Join(o.out, "report.md")
	if err := os.WriteFile(reportPath, []byte(report.String()), 0o644); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(resultsJSON(results), "", "  ")
	_ = os.WriteFile(filepath.Join(o.out, "findings.json"), raw, 0o644)
	fmt.Print(report.String())
	fmt.Fprintf(os.Stderr, "Report and screenshots: %s\n", o.out)
	if failed == len(results) {
		return errors.New("no one got through the page")
	}
	return nil
}

type resultJSON struct {
	Who      string         `json:"who"`
	Error    string         `json:"error,omitempty"`
	Findings []twin.Finding `json:"findings"`
	Steps    []twin.Step    `json:"steps"`
}

type twinResult struct {
	name     string
	steps    []twin.Step
	findings []twin.Finding
	err      error
}

func resultsJSON(rs []twinResult) []resultJSON {
	out := []resultJSON{}
	for _, r := range rs {
		j := resultJSON{Who: r.name, Findings: r.findings, Steps: r.steps}
		if j.Findings == nil {
			j.Findings = []twin.Finding{}
		}
		if r.err != nil {
			j.Error = r.err.Error()
		}
		out = append(out, j)
	}
	return out
}

// reorderFlags lets flags come after the address too (parallelpreview twin https://x --desktop).
func reorderFlags(args []string, fs *flag.FlagSet) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if f := fs.Lookup(name); f != nil && !strings.Contains(a, "=") {
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
					if i+1 < len(args) {
						flags = append(flags, args[i+1])
						i++
					}
				}
			}
			continue
		}
		rest = append(rest, a)
	}
	return append(flags, rest...)
}

func defaultTwinDataDir() string {
	if d := os.Getenv("PARALLELPREVIEW_HOME"); d != "" {
		return filepath.Join(d, "twin")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".parallelpreview", "twin")
}

func loadProfile(path string) (*twin.Profile, error) {
	p := &twin.Profile{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, p); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

func saveProfile(path string, p *twin.Profile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// localItem is one line of `node twin-capture.mjs --print`.
type localItem struct {
	Kind         string `json:"kind"`
	Text         string `json:"text"`
	RepliedTo    string `json:"repliedTo"`
	At           string `json:"at"`
	Conversation string `json:"conversation"`
	Client       string `json:"client"`
	Source       string `json:"source"`
	ReportID     string `json:"reportId"`
	From         *struct {
		Kind     string `json:"kind"`
		TenantID string `json:"tenantId"`
		Name     string `json:"name"`
	} `json:"from"`
}

// scanThisComputer runs the adapter's own reader of local history (twin-capture.mjs, the same one the hosted
// service's adapter uses) with Node, and returns what it found. Nothing is sent anywhere.
func scanThisComputer(ctx context.Context, days int) ([]localItem, error) {
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, errors.New("reading your history needs Node.js 20 or later on PATH (or pass --no-learn)")
	}
	dir, err := os.MkdirTemp("", "parallelpreview-capture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	script := filepath.Join(dir, "twin-capture.mjs")
	if err := os.WriteFile(script, adapter.TwinCapture, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, node, script, "--print", "--days", fmt.Sprint(days))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	var items []localItem
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var it localItem
		if json.Unmarshal(sc.Bytes(), &it) == nil && strings.TrimSpace(it.Text) != "" {
			items = append(items, it)
		}
	}
	return items, sc.Err()
}

// materials turns local items into learning material; an item's id is its report or its content, so it is learned once.
// Reports other people sent on your versions are not your words: your account is the one most reports come from.
func materials(items []localItem) []twin.Material {
	sent := map[string]int{}
	you := ""
	for _, it := range items {
		if it.From != nil && it.From.TenantID != "" {
			if sent[it.From.TenantID]++; sent[it.From.TenantID] > sent[you] {
				you = it.From.TenantID
			}
		}
	}
	out := make([]twin.Material, 0, len(items))
	for _, it := range items {
		if f := it.From; f != nil && f.TenantID != you && !(f.Kind == "guest" && f.Name == "") {
			continue
		}
		same := it.Kind + "\x00" + it.Text + "\x00" + it.RepliedTo
		if it.ReportID != "" {
			same = "report:" + it.ReportID
		}
		sum := sha256.Sum256([]byte(same))
		at, err := time.Parse(time.RFC3339, it.At)
		if err != nil {
			at = time.Now()
		}
		out = append(out, twin.Material{ID: hex.EncodeToString(sum[:16]), Kind: it.Kind, Text: it.Text, RepliedTo: it.RepliedTo,
			Conversation: it.Conversation, Source: it.Source, SaidAt: at})
	}
	return out
}

// lineHere is what you said in the newest conversation held in this folder: the twin checks the page against it,
// the way it checks a hand-over against what you asked for.
func lineHere(items []localItem) []twin.LineItem {
	cwd, _ := os.Getwd()
	here := filepath.Base(cwd)
	newest, newestAt := "", ""
	for _, it := range items {
		if it.Kind == "reply" && it.Source == here && it.At > newestAt {
			newest, newestAt = it.Conversation, it.At
		}
	}
	if newest == "" {
		return nil
	}
	var said []localItem
	for _, it := range items {
		if it.Kind == "reply" && it.Conversation == newest {
			said = append(said, it)
		}
	}
	sort.SliceStable(said, func(i, j int) bool { return said[i].At > said[j].At })
	line := make([]twin.LineItem, 0, len(said))
	for _, it := range said {
		line = append(line, twin.LineItem{Text: it.Text, RepliedTo: it.RepliedTo})
	}
	return twin.TrimLine(line)
}
