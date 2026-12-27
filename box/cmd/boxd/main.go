package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/parallel-preview/parallelpreview/box"
)

var version = "dev"

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func usage() {
	fmt.Fprintln(os.Stderr, `boxd serve      run the box daemon (started by systemd)
boxd version    print the version

Environment: SBX_WORK_DIR (/work), SBX_HOSTS (/etc/sbx/hosts), SBX_API_PORT (9095), SBX_SCENE_PORT (80),
SBX_IMDS (http://169.254.169.254), SBX_IDENTITY_FILE (JSON identity for machines without IMDS),
SBX_NO_DISPLAY=1 (no Xvfb), SBX_APP_ORIGINS (self-hosted app origins, comma-separated),
SBX_DNS_RELOAD_CMD (systemctl reload dnsmasq.service)`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "serve":
		serve()
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func serve() {
	cfg := box.Config{
		WorkDir:   env("SBX_WORK_DIR", "/work"),
		HostsPath: env("SBX_HOSTS", "/etc/sbx/hosts"),
		APIPort:   envInt("SBX_API_PORT", 9095),
		ScenePort: envInt("SBX_SCENE_PORT", 80),
		Version:   version,
		Display:   os.Getenv("SBX_NO_DISPLAY") == "",
	}
	// Self-hosted: the app is not on the hosted domain, so scenes must allow it to embed them and load the review toolbar from it (comma-separated origins).
	if v := os.Getenv("SBX_APP_ORIGINS"); v != "" {
		box.SetAppOrigins(strings.Split(v, ","))
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// Machines that are not EC2 (self-hosted hosts, Docker containers) have no IMDS; read the identity from SBX_IDENTITY_FILE instead.
	imds := box.NewIMDS(env("SBX_IMDS", "http://169.254.169.254"))
	if p := os.Getenv("SBX_IDENTITY_FILE"); p != "" {
		imds = box.NewFileIMDS(p)
	}
	b, err := box.New(ctx, cfg, box.Deps{
		IMDS:      imds,
		DNSReload: box.ReloadCommand(env("SBX_DNS_RELOAD_CMD", "systemctl reload dnsmasq.service")),
	})
	if err != nil {
		log.Fatalf("[boxd] init: %v", err)
	}
	log.Printf("[boxd] version=%s box=%s", version, b.BoxID())
	if err := b.Run(ctx); err != nil {
		log.Fatalf("[boxd] %v", err)
	}
	log.Printf("[boxd] exited")
}
