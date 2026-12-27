package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/edge"
	"github.com/parallel-preview/parallelpreview/server/keys"
	"github.com/parallel-preview/parallelpreview/server/leader"
	"github.com/parallel-preview/parallelpreview/server/localauth"
	"github.com/parallel-preview/parallelpreview/server/mcp"
	"github.com/parallel-preview/parallelpreview/server/migrations"
	"github.com/parallel-preview/parallelpreview/server/oauth"
	"github.com/parallel-preview/parallelpreview/server/placement"
	"github.com/parallel-preview/parallelpreview/server/speech"
)

// serve runs the self-hosted server: the API (/v1), MCP (/mcp), the internal endpoints boxes and the box host
// call, the box pages (<box>.<box domain>), the app's built pages (WEB_DIR) and the files store. compose.yaml
// starts it; docs/self-host.md lists its settings. The secrets it needs are made on the first start (secrets.go).
func init() {
	register("serve", "run the server (compose.yaml starts it)", runServe)
}

const (
	// boxImageID is the server's name for the one box image a self-hosted server has.
	boxImageID = "local"
	schema     = "parallelpreview"
	// The box image's own ports.
	boxdPort     = 9095
	boxScenePort = 80
)

var domainRe = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)*$`)

type serveConfig struct {
	port        int
	postgresURI string
	// appURL is the address people open; controlURL is the same server as a box reaches it.
	appURL     string
	controlURL string
	// boxDomain: box pages open at <id>-<key>.<boxDomain>, each on its own origin. Browsers send every name under
	// localhost to this computer; a domain of the person's own reaches other devices through their proxy.
	boxDomain string
	webDir    string
	// ai is the person's own model (ANTHROPIC_API_KEY or OPENAI_API_KEY); nil without a key.
	ai ai.Client
}

func serveConfigFromEnv() (serveConfig, error) {
	c := serveConfig{
		port:        envInt("PORT", 8080),
		postgresURI: os.Getenv("POSTGRES_URI"),
		controlURL:  strings.TrimRight(os.Getenv("CONTROL_URL"), "/"),
		boxDomain:   strings.ToLower(envOr("BOX_DOMAIN", "localhost")),
		webDir:      os.Getenv("WEB_DIR"),
		ai:          ai.FromEnv(os.Getenv),
	}
	if c.postgresURI == "" || c.controlURL == "" {
		return c, errors.New("serve needs POSTGRES_URI and CONTROL_URL (the server's address as a box reaches it); compose.yaml sets both")
	}
	c.appURL = strings.TrimRight(envOr("APP_URL", fmt.Sprintf("http://localhost:%d", c.port)), "/")
	if u, err := url.Parse(c.appURL); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return c, fmt.Errorf("APP_URL %q is not an http(s) address", c.appURL)
	}
	if !domainRe.MatchString(c.boxDomain) {
		return c, fmt.Errorf("BOX_DOMAIN %q is not a domain name like boxes.example.com", c.boxDomain)
	}
	return c, nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := serveConfigFromEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sec, err := ensureSecrets()
	if err != nil {
		return fmt.Errorf("secrets: %w", err)
	}
	pool, err := db.Open(ctx, cfg.postgresURI, schema)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	signer, err := boxes.NewSigner(sec.SigningSecret)
	if err != nil {
		return err
	}
	cipher, err := boxes.NewCipher(sec.SecretsKey)
	if err != nil {
		return err
	}
	files, err := newDiskFiles(filepath.Join(dataDir(), "files"), cfg.appURL, []byte(sec.SigningSecret))
	if err != nil {
		return fmt.Errorf("files: %w", err)
	}

	keyStore := &keys.Store{DB: pool}
	owner := &localauth.Owner{DB: pool, Keys: keyStore, Token: sec.OwnerToken}
	if err := owner.Ensure(ctx); err != nil {
		return fmt.Errorf("owner account: %w", err)
	}
	authn := boxes.NewAuthCache(owner)

	store := boxes.NewStore(pool)
	microvm := boxes.NewMicroVM(store, placement.NewHostdClient(), signer, boxImageID, boxHostPort, cfg.controlURL)
	svc := boxes.NewService(boxes.Deps{
		Store: store, Boxd: boxes.NewBoxdClient(boxdPort, boxScenePort), Artifacts: files, BoxFiles: files.at(cfg.controlURL),
		Signer: signer, Cipher: cipher, Domain: cfg.boxDomain, BoxPages: boxPages(cfg.appURL),
		AppURL: cfg.appURL, FilesBaseURL: cfg.appURL, PublicAPIURL: cfg.appURL,
		MicroVM: microvm, MicroVMOnly: true, DockerArch: runtime.GOARCH, FreezeAfter: 30 * time.Minute, ReviewFreezeAfter: 30 * time.Minute,
		BackgroundBusy: 2 * time.Hour, URLBusy: 30 * time.Minute, Stage: "self",
		AI: withLocalPictures(cfg.ai, files),
	})
	svc.ResumePublishWork(ctx)
	svc.ResumeTwinRuns(ctx)
	svc.ResumeTwinLearning(ctx)

	origins := []string{cfg.appURL}
	if os.Getenv("GIN_MODE") == "" {
		gin.SetMode(gin.ReleaseMode)
	}
	router := gin.New()
	router.Use(gin.Recovery(), selfCORS(origins), selfBodyLimit())
	router.GET("/healthz", func(c *gin.Context) {
		pingCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if err := pool.PingContext(pingCtx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "error": "postgres: " + err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "stage": "self", "version": version})
	})
	router.Any(localFilesPath+"*key", gin.WrapH(files))

	relay := boxes.NewRelay(svc, authn, origins)
	stt := ai.SpeechFromEnv(os.Getenv)
	if stt != nil {
		relay.SetTranscription(speech.Sentences{Transcriber: stt})
	}
	rest := boxes.NewREST(svc, authn, relay)
	rest.Register(router)
	internalAPI := boxes.NewInternalAPI(svc, owner, "", sec.InternalToken)
	internalAPI.Register(router)

	mcpServer := mcp.New(svc, authn, mcp.NewLogsForwarder("", "", version), version)
	oauthSvc := &oauth.Service{DB: pool, Keys: keyStore, Cfg: oauth.Config{Issuer: cfg.appURL, AppURL: cfg.appURL},
		RequireSession: owner.RequireSession(), Tenant: localauth.TenantID}
	oauthSvc.Register(router)
	mcpServer.SetResourceMetadataURL(oauthSvc.Cfg.ResourceMetadataURLFor)
	router.Any("/mcp", gin.WrapH(mcpServer))
	keys.Register(router, keyStore, owner.RequireSession(), localauth.TenantID)
	owner.Register(router)

	if cfg.webDir != "" {
		pages, err := appPages(cfg.webDir, map[string]string{"speech": on(stt != nil), "cash": os.Getenv("PARALLELPREVIEW_CASH_SIGN")})
		if err != nil {
			return fmt.Errorf("app pages: %w", err)
		}
		router.NoRoute(pages)
	}

	// Box pages: <id>-<key>.<box domain>[:port] go to the box; everything else to the router.
	scenes := edge.New(store, cfg.boxDomain, boxScenePort, false)
	scenes.EnableWake(edge.NewControlWaker(fmt.Sprintf("http://127.0.0.1:%d", cfg.port), sec.InternalToken))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isBoxHost(r.Host, cfg.boxDomain) {
			scenes.ServeHTTP(w, r)
			return
		}
		router.ServeHTTP(w, r)
	})

	singletons := []func(context.Context){
		boxes.NewReaper(svc).Run,
		boxes.NewReviewWaker(svc, nil).Run,
		boxes.NewPersonWaker(svc).Run,
	}
	go leader.New(pool, "self-singletons").Run(ctx, func(ctx context.Context) {
		var wg sync.WaitGroup
		for _, run := range singletons {
			wg.Add(1)
			go func() {
				defer wg.Done()
				run(ctx)
			}()
		}
		wg.Wait()
	})
	go relay.Run(ctx)

	srv := &http.Server{Addr: fmt.Sprintf(":%d", cfg.port), Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		relay.Drain()
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	fmt.Printf("\nParallelPreview %s is running.\n\n  Open       %s/#token=%s\n  Your AI    npx -y parallelpreview-mcp install claude-code --server %s\n\nThe link signs you in; keep it to yourself.\n\n",
		version, cfg.appURL, sec.OwnerToken, cfg.appURL)
	if cfg.ai == nil {
		fmt.Print("No model yet: set ANTHROPIC_API_KEY or OPENAI_API_KEY to have your twin and AI testers use each version.\n\n")
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// isBoxHost: the request is for a box page (<label>.<domain>, any port).
func isBoxHost(host, domain string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	label, ok := strings.CutSuffix(host, "."+strings.ToLower(domain))
	return ok && label != "" && !strings.Contains(label, ".")
}

// on is "on" for true, "" for false.
func on(v bool) string {
	if v {
		return "on"
	}
	return ""
}

// appPages serves the app's built pages; paths that are not files get index.html (the app routes itself), with marks in
// it for what the app has to know about this server: speech (it turns speech into text, so the app shows its
// microphones) and cash (the sign written before money offered to testers).
func appPages(dir string, marks map[string]string) (gin.HandlerFunc, error) {
	index, err := os.ReadFile(filepath.Join(dir, "index.html"))
	if err != nil {
		return nil, err
	}
	for name, content := range marks {
		if content != "" {
			index = bytes.Replace(index, []byte("</head>"), []byte(`<meta name="parallelpreview-`+name+`" content="`+html.EscapeString(content)+`" /></head>`), 1)
		}
	}
	files := http.FileServer(http.Dir(dir))
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead ||
			strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/internal/") || strings.HasPrefix(p, "/.well-known/") || p == "/mcp" {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		clean := filepath.Join(dir, filepath.FromSlash(filepath.Clean("/"+p)))
		if info, err := os.Stat(clean); err != nil || info.IsDir() {
			c.Header("Cache-Control", "no-cache")
			c.Data(http.StatusOK, "text/html; charset=utf-8", index)
			return
		}
		files.ServeHTTP(c.Writer, c.Request)
	}, nil
}

// selfCORS lets the app's own origins call the API with credentials.
func selfCORS(origins []string) gin.HandlerFunc {
	allowed := map[string]bool{}
	for _, o := range origins {
		allowed[o] = true
	}
	return func(c *gin.Context) {
		if origin := c.GetHeader("Origin"); origin != "" && allowed[strings.TrimRight(origin, "/")] {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, Mcp-Protocol-Version")
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			c.Header("Access-Control-Expose-Headers", "Mcp-Session-Id")
			c.Header("Vary", "Origin")
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// selfBodyLimit caps request bodies at 1 MiB, except the uploads that limit themselves (sync, reports,
// messages, persistent folders, the files store).
func selfBodyLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		if strings.HasPrefix(p, "/v1/boxes/") && (strings.HasSuffix(p, "/sync") || strings.HasSuffix(p, "/messages") || strings.HasSuffix(p, "/reports")) ||
			strings.HasPrefix(p, "/v1/designs/") && strings.HasSuffix(p, "/reports") ||
			strings.HasPrefix(p, "/v1/persist/") && strings.HasSuffix(p, "/content") ||
			strings.HasPrefix(p, localFilesPath) {
			c.Next()
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
		}
		c.Next()
	}
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// boxPages is how the address people open differs from https on the usual port: box pages share both with it.
func boxPages(appURL string) boxes.PageAddress {
	u, _ := url.Parse(appURL)
	return boxes.PageAddress{Scheme: u.Scheme, Port: u.Port()}
}
