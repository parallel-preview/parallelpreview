package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/parallel-preview/parallelpreview/dockerhost"
)

// boxhost runs the Docker box host: it registers with the server and runs each box as a container next to it.
// compose.yaml starts it in the server's image with this machine's Docker socket and the server's data folder.
func init() {
	register("boxhost", "run boxes as containers on this machine's Docker (compose.yaml starts it)", runBoxHost)
}

// boxHostName is this container's name on the network it shares with the server, and the host's id there.
const boxHostName = "boxhost"

const boxHostPort = 9700

func runBoxHost(args []string) error {
	fs := flag.NewFlagSet("boxhost", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sec, err := readSecrets()
	if err != nil {
		return fmt.Errorf("the server's data folder: %w (the server makes it on its first start)", err)
	}
	slots := 0.0
	if v := os.Getenv("BOX_SLOTS"); v != "" {
		if slots, err = strconv.ParseFloat(v, 64); err != nil || slots <= 0 {
			return fmt.Errorf("BOX_SLOTS %q is not a number of slots", v)
		}
	}
	server := envOr("SERVER_URL", "http://server:8080")
	root := dataDir() + "/boxhost"
	token, err := dockerhost.Register(ctx, server, sec.InternalToken, boxHostName, root)
	if err != nil {
		return err
	}
	host := dockerhost.New(dockerhost.Config{
		HostID: boxHostName, Address: boxHostName, Token: token, ControlURL: server, Root: root,
		ImageID: boxImageID, Image: envOr("BOX_IMAGE", "ghcr.io/parallel-preview/box:latest"), Slots: dockerhost.Size(slots),
		Network: envOr("BOX_NETWORK", "parallelpreview-boxes"),
		BoxEnv:  []string{"SBX_APP_ORIGINS=" + origin(os.Getenv("APP_URL"))},
	}, nil)
	if err := host.Check(ctx); err != nil {
		return err
	}
	go host.RunControlLoop(ctx)

	srv := &http.Server{Addr: net.JoinHostPort("", strconv.Itoa(boxHostPort)), Handler: host.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Printf("[boxhost] %s slots, box image %s", host.Config().Slots, host.Config().Image)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// origin is scheme://host[:port] of a URL.
func origin(u string) string {
	if p, err := url.Parse(u); err == nil && p.Scheme != "" && p.Host != "" {
		return p.Scheme + "://" + p.Host
	}
	return u
}
