// boxctl is a command-line client of boxd, for testing and local development, and an example of how control calls
// boxd. In production only control and edge can reach a box; for testing, this tool calls a box's :9095 directly
// through a temporary security group rule.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/box"
)

func usage() {
	fmt.Fprintln(os.Stderr, `boxctl <command> [flags]

Box commands (all need --box http://IP:9095):
  health          --token <bootToken or boxToken>
  claim           --boot-token T --box-token X --box-id ID --tenant T --scene HOST --service name:port ... [--external URL] [--secret K=V ...] [--idle-min N] [--key B64] [--registry server,user,pass]
  exec            --token X [--cwd DIR] [--timeout SEC] [--bg] -- <cmd>
  proc            --token X --bg-id ID [--tail N] [--kill]
  wire            --token X [--service NAME --mode box|external]
  shot            --token X [--target screen|url --url U] [--upload-url U] [--out FILE]
  record          --token X --action start|stop [--upload-url U]
  get             --token X --path P --upload-url U
  sync            --token X --path LOCALDIR --dest DEST
  registry        --token X --server S --username U --password P
  takeover-end    --token X
  shutdown        --token T [--reason R]
  wait            --token T --state ready|spare|terminated [--timeout 120s]

Local tools:
  takeover-token  --key B64 --box-id ID [--ttl 30m]
  new-key
  mock-control    [--listen :8099]
  mock-upload     [--listen :8097] [--dir DIR]      (fake presigned URL: PUT saves the file)
  mock-imds       [--listen 127.0.0.1:8098] --control-url U --box-id ID --boot-token T [--private-ip IP] [--public-ip IP]`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "health":
		simpleCall(args, http.MethodGet, "/health", nil)
	case "claim":
		claim(args)
	case "exec":
		execCmd(args)
	case "proc":
		proc(args)
	case "wire":
		wire(args)
	case "shot":
		shot(args)
	case "record":
		record(args)
	case "get":
		get(args)
	case "sync":
		syncCmd(args)
	case "registry":
		registry(args)
	case "takeover-end":
		simpleCall(args, http.MethodPost, "/takeover/end", nil)
	case "shutdown":
		shutdown(args)
	case "wait":
		wait(args)
	case "takeover-token":
		takeoverToken(args)
	case "new-key":
		fmt.Println(newKey())
	case "mock-control":
		mockControl(args)
	case "mock-upload":
		mockUpload(args)
	case "mock-imds":
		mockIMDS(args)
	default:
		usage()
	}
}

type client struct {
	base  string
	token string
	http  *http.Client
}

func newFlags(name string) (*flag.FlagSet, *client) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	c := &client{http: &http.Client{Timeout: 70 * time.Minute}}
	fs.StringVar(&c.base, "box", os.Getenv("BOX_URL"), "boxd API address, like http://10.0.1.23:9095 (or the BOX_URL environment variable)")
	fs.StringVar(&c.token, "token", os.Getenv("BOX_TOKEN"), "Bearer token (or the BOX_TOKEN environment variable)")
	return fs, c
}

func (c *client) need() {
	if c.base == "" {
		log.Fatal("missing --box")
	}
	if c.token == "" {
		log.Fatal("missing --token")
	}
}

func (c *client) do(method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequest(method, strings.TrimRight(c.base, "/")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.http.Do(req)
}

func (c *client) json(method, path string, body any) map[string]any {
	var rd io.Reader
	ct := ""
	if body != nil {
		buf, _ := json.Marshal(body)
		rd = bytes.NewReader(buf)
		ct = "application/json"
	}
	resp, err := c.do(method, path, rd, ct)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "HTTP %d\n", resp.StatusCode)
		printJSON(out, raw)
		os.Exit(1)
	}
	return out
}

func printJSON(m map[string]any, raw []byte) {
	if m == nil {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(m)
}

func simpleCall(args []string, method, path string, body any) {
	fs, c := newFlags(path)
	_ = fs.Parse(args)
	c.need()
	printJSON(c.json(method, path, body), nil)
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func newKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func claim(args []string) {
	fs, c := newFlags("claim")
	var services, secrets listFlag
	bootToken := fs.String("boot-token", os.Getenv("BOOT_TOKEN"), "the bootToken from user-data")
	boxToken := fs.String("box-token", "", "the boxToken used after claim (generated and printed if empty)")
	boxID := fs.String("box-id", "", "box id (must match user-data)")
	tenant := fs.String("tenant", "acceptance", "tenantId")
	scene := fs.String("scene", "", "sceneHost; <box-id>.localhost if empty")
	external := fs.String("external", "", "externalBaseUrl")
	idle := fs.Int("idle-min", 0, "idleTimeoutMin")
	key := fs.String("key", "", "takeoverKey in base64 (generated and printed if empty)")
	reg := fs.String("registry", "", "server,username,password")
	fs.Var(&services, "service", "name:port or name:port:targetPort; repeatable")
	fs.Var(&secrets, "secret", "K=V; repeatable")
	_ = fs.Parse(args)
	if c.base == "" || *bootToken == "" || *boxID == "" {
		log.Fatal("missing --box, --boot-token or --box-id")
	}
	c.token = *bootToken
	req := box.ClaimRequest{BoxID: *boxID, BoxToken: *boxToken, TakeoverKey: *key, TenantID: *tenant, SceneHost: *scene, ExternalBaseURL: *external, IdleTimeoutMin: *idle, Secrets: map[string]string{}}
	if req.BoxToken == "" {
		req.BoxToken = strings.TrimRight(newKey(), "=")
	}
	if req.TakeoverKey == "" {
		req.TakeoverKey = newKey()
	}
	if req.SceneHost == "" {
		req.SceneHost = *boxID + ".localhost"
	}
	for _, s := range services {
		parts := strings.Split(s, ":")
		if len(parts) != 2 && len(parts) != 3 {
			log.Fatalf("--service needs name:port or name:port:targetPort, got %q", s)
		}
		port, err := strconv.Atoi(parts[1])
		if err != nil {
			log.Fatalf("--service needs name:port or name:port:targetPort, got %q", s)
		}
		spec := box.ServiceSpec{Name: parts[0], Port: port}
		if len(parts) == 3 {
			if spec.TargetPort, err = strconv.Atoi(parts[2]); err != nil {
				log.Fatalf("--service targetPort is not a number: %q", s)
			}
		}
		req.Services = append(req.Services, spec)
	}
	for _, s := range secrets {
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			log.Fatalf("--secret needs K=V, got %q", s)
		}
		req.Secrets[k] = v
	}
	if *reg != "" {
		parts := strings.SplitN(*reg, ",", 3)
		if len(parts) != 3 {
			log.Fatal("--registry needs server,username,password")
		}
		req.Registry = &box.RegistryLogin{Server: parts[0], Username: parts[1], Password: parts[2]}
	}
	fmt.Fprintf(os.Stderr, "boxToken=%s\ntakeoverKey=%s\n", req.BoxToken, req.TakeoverKey)
	start := time.Now()
	out := c.json(http.MethodPost, "/claim", req)
	fmt.Fprintf(os.Stderr, "claim took %s\n", time.Since(start).Round(time.Millisecond))
	printJSON(out, nil)
}

func execCmd(args []string) {
	fs, c := newFlags("exec")
	cwd := fs.String("cwd", "", "working directory (relative to /work)")
	timeout := fs.Int("timeout", 0, "timeoutSec")
	bg := fs.Bool("bg", false, "run in the background")
	_ = fs.Parse(args)
	c.need()
	cmd := strings.Join(fs.Args(), " ")
	if cmd == "" {
		log.Fatal("missing command (put it after --)")
	}
	out := c.json(http.MethodPost, "/exec", box.ExecRequest{Cmd: cmd, Cwd: *cwd, TimeoutSec: *timeout, Background: *bg})
	if *bg {
		printJSON(out, nil)
		return
	}
	if s, _ := out["stdout"].(string); s != "" {
		fmt.Print(s)
	}
	if s, _ := out["stderr"].(string); s != "" {
		fmt.Fprint(os.Stderr, s)
	}
	code, _ := out["exitCode"].(float64)
	fmt.Fprintf(os.Stderr, "exit=%d %vms timedOut=%v\n", int(code), out["durationMs"], out["timedOut"])
	if code != 0 {
		os.Exit(int(code))
	}
}

func proc(args []string) {
	fs, c := newFlags("proc")
	id := fs.String("bg-id", "", "bgId")
	tail := fs.Int("tail", 16384, "bytes from the end of the log")
	kill := fs.Bool("kill", false, "kill it")
	_ = fs.Parse(args)
	c.need()
	if *id == "" {
		printJSON(c.json(http.MethodGet, "/procs", nil), nil)
		return
	}
	if *kill {
		printJSON(c.json(http.MethodDelete, "/procs/"+*id, nil), nil)
		return
	}
	out := c.json(http.MethodGet, "/procs/"+*id+"?tail="+strconv.Itoa(*tail), nil)
	fmt.Fprintf(os.Stderr, "bgId=%s running=%v exitCode=%v cmd=%v\n", *id, out["running"], out["exitCode"], out["cmd"])
	fmt.Print(out["logTail"])
}

func wire(args []string) {
	fs, c := newFlags("wire")
	service := fs.String("service", "", "service name")
	mode := fs.String("mode", "", "box or external")
	_ = fs.Parse(args)
	c.need()
	if *service == "" {
		printJSON(c.json(http.MethodGet, "/wire", nil), nil)
		return
	}
	printJSON(c.json(http.MethodPost, "/wire", map[string]string{"service": *service, "mode": *mode}), nil)
}

func shot(args []string) {
	fs, c := newFlags("shot")
	target := fs.String("target", "screen", "screen or url")
	u := fs.String("url", "", "the URL for target=url")
	upload := fs.String("upload-url", "", "presigned upload URL")
	out := fs.String("out", "", "without upload-url, save the PNG to this file")
	_ = fs.Parse(args)
	c.need()
	body, _ := json.Marshal(map[string]string{"target": *target, "url": *u, "uploadUrl": *upload})
	resp, err := c.do(http.MethodPost, "/shot", bytes.NewReader(body), "application/json")
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		log.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	if *upload != "" {
		fmt.Println(string(raw))
		return
	}
	if *out == "" {
		*out = fmt.Sprintf("shot-%d.png", time.Now().Unix())
	}
	if err := os.WriteFile(*out, raw, 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("saved %s (%d bytes)\n", *out, len(raw))
}

func record(args []string) {
	fs, c := newFlags("record")
	action := fs.String("action", "", "start or stop")
	upload := fs.String("upload-url", "", "presigned upload URL for stop")
	_ = fs.Parse(args)
	c.need()
	printJSON(c.json(http.MethodPost, "/shot/record", map[string]string{"action": *action, "uploadUrl": *upload}), nil)
}

func get(args []string) {
	fs, c := newFlags("get")
	path := fs.String("path", "", "path in the box, relative to /work")
	upload := fs.String("upload-url", "", "presigned upload URL")
	_ = fs.Parse(args)
	c.need()
	printJSON(c.json(http.MethodPost, "/get", map[string]string{"path": *path, "uploadUrl": *upload}), nil)
}

func syncCmd(args []string) {
	fs, c := newFlags("sync")
	path := fs.String("path", "", "local directory")
	dest := fs.String("dest", "", "destination in the box, relative to /work")
	_ = fs.Parse(args)
	c.need()
	if *path == "" || *dest == "" {
		log.Fatal("missing --path or --dest")
	}
	tar := exec.Command("tar", "-czf", "-", "-C", *path, "--exclude=node_modules", "--exclude=.git", ".")
	var buf bytes.Buffer
	tar.Stdout = &buf
	tar.Stderr = os.Stderr
	if err := tar.Run(); err != nil {
		log.Fatal(err)
	}
	resp, err := c.do(http.MethodPost, "/sync?dest="+*dest, &buf, "application/gzip")
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		log.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	fmt.Println(string(raw))
}

func registry(args []string) {
	fs, c := newFlags("registry")
	server := fs.String("server", "", "registry")
	user := fs.String("username", "AWS", "username")
	pass := fs.String("password", "", "password")
	_ = fs.Parse(args)
	c.need()
	printJSON(c.json(http.MethodPost, "/registry", box.RegistryLogin{Server: *server, Username: *user, Password: *pass}), nil)
}

func shutdown(args []string) {
	fs, c := newFlags("shutdown")
	reason := fs.String("reason", "boxctl", "reason")
	_ = fs.Parse(args)
	c.need()
	printJSON(c.json(http.MethodPost, "/shutdown", map[string]string{"reason": *reason}), nil)
}

// wait waits for the box to reach the given state; tests use it to time a cold start (booting or spare) and a claim (ready).
func wait(args []string) {
	fs, c := newFlags("wait")
	want := fs.String("state", "ready", "state to wait for; several separated by commas")
	timeout := fs.Duration("timeout", 3*time.Minute, "how long to wait at most")
	_ = fs.Parse(args)
	c.need()
	c.http.Timeout = 5 * time.Second
	wants := strings.Split(*want, ",")
	start := time.Now()
	deadline := start.Add(*timeout)
	for time.Now().Before(deadline) {
		resp, err := c.do(http.MethodGet, "/health", nil, "")
		if err == nil {
			var h box.Health
			_ = json.NewDecoder(resp.Body).Decode(&h)
			resp.Body.Close()
			for _, w := range wants {
				if string(h.State) == strings.TrimSpace(w) {
					fmt.Printf("state=%s after %s\n", h.State, time.Since(start).Round(time.Millisecond))
					return
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	log.Fatalf("waited %s, still not %s", *timeout, *want)
}

func takeoverToken(args []string) {
	fs := flag.NewFlagSet("takeover-token", flag.ExitOnError)
	key := fs.String("key", "", "takeoverKey base64")
	boxID := fs.String("box-id", "", "box id")
	ttl := fs.Duration("ttl", 30*time.Minute, "validity")
	_ = fs.Parse(args)
	k, err := box.DecodeTakeoverKey(*key)
	if err != nil || *boxID == "" {
		log.Fatalf("missing --key or --box-id: %v", err)
	}
	fmt.Println(box.MakeTakeoverToken(k, *boxID, time.Now().Add(*ttl), box.NewNonce()))
}

// mockControl receives a box's registration and heartbeats and prints them, so the box's messages are visible without control.
func mockControl(args []string) {
	fs := flag.NewFlagSet("mock-control", flag.ExitOnError)
	listen := fs.String("listen", ":8099", "listen address")
	_ = fs.Parse(args)
	mux := http.NewServeMux()
	handler := func(kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			log.Printf("%s box=%s auth=%q state=%v", kind, r.PathValue("id"), r.Header.Get("Authorization"), m["state"])
			if kind == "report" {
				log.Printf("report body: %s", raw)
			}
			w.WriteHeader(http.StatusOK)
		}
	}
	mux.HandleFunc("POST /v1/internal/boxes/{id}/report", handler("report"))
	mux.HandleFunc("POST /v1/internal/boxes/{id}/heartbeat", handler("heartbeat"))
	log.Printf("mock control on %s", *listen)
	log.Fatal(http.ListenAndServe(*listen, mux))
}

// mockUpload stands in for an S3 presigned URL: PUT /<name> saves DIR/<name> and prints the Content-Type and length.
func mockUpload(args []string) {
	fs := flag.NewFlagSet("mock-upload", flag.ExitOnError)
	listen := fs.String("listen", ":8097", "listen address")
	dir := fs.String("dir", os.TempDir(), "directory to save into")
	_ = fs.Parse(args)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /{name}", func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Create(*dir + "/" + r.PathValue("name"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n, _ := io.Copy(f, r.Body)
		f.Close()
		log.Printf("upload %s: %d bytes type=%s content-length=%s", r.PathValue("name"), n, r.Header.Get("Content-Type"), r.Header.Get("Content-Length"))
		w.WriteHeader(http.StatusOK)
	})
	log.Printf("mock upload on %s dir=%s", *listen, *dir)
	log.Fatal(http.ListenAndServe(*listen, mux))
}

// mockIMDS stands in for IMDSv2 when boxd runs locally (in a container), with SBX_IMDS pointing here.
func mockIMDS(args []string) {
	fs := flag.NewFlagSet("mock-imds", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8098", "listen address")
	controlURL := fs.String("control-url", "http://127.0.0.1:8099", "controlUrl")
	boxID := fs.String("box-id", "localbox", "boxId")
	bootToken := fs.String("boot-token", "local-boot-token-0123456789", "bootToken")
	privateIP := fs.String("private-ip", "127.0.0.1", "local-ipv4")
	publicIP := fs.String("public-ip", "", "public-ipv4")
	spotAfter := fs.Duration("spot-after", 0, "simulate a spot reclaim after this long (0 never)")
	_ = fs.Parse(args)
	started := time.Now()
	ud, _ := json.Marshal(box.BootConfig{ControlURL: *controlURL, BoxID: *boxID, BootToken: *bootToken})
	data := map[string]string{
		"/latest/user-data":                             string(ud),
		"/latest/meta-data/instance-id":                 "i-local",
		"/latest/meta-data/local-ipv4":                  *privateIP,
		"/latest/meta-data/placement/availability-zone": "local-1a",
		"/latest/meta-data/instance-type":               "local",
	}
	if *publicIP != "" {
		data["/latest/meta-data/public-ipv4"] = *publicIP
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /latest/api/token", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("mock-token")) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-aws-ec2-metadata-token") != "mock-token" {
			http.Error(w, "token required", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/latest/meta-data/spot/instance-action" {
			if *spotAfter > 0 && time.Since(started) > *spotAfter {
				_, _ = fmt.Fprintf(w, `{"action":"terminate","time":%q}`, time.Now().Add(2*time.Minute).UTC().Format(time.RFC3339))
				return
			}
			http.NotFound(w, r)
			return
		}
		v, ok := data[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(v))
	})
	log.Printf("mock imds on %s box=%s", *listen, *boxID)
	log.Fatal(http.ListenAndServe(*listen, mux))
}
