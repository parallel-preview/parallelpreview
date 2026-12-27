package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSecretsAreMadeOnceAndReadByTheBoxHost(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir()+"/data")
	if _, err := readSecrets(); err == nil {
		t.Fatal("no secrets before the server's first start")
	}
	first, err := ensureSecrets()
	if err != nil {
		t.Fatal(err)
	}
	again, err := ensureSecrets()
	if err != nil || again != first {
		t.Fatalf("second start: %v, same=%v", err, again == first)
	}
	if got, err := readSecrets(); err != nil || got != first {
		t.Fatalf("box host: %v", err)
	}
	if info, err := os.Stat(secretsPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file: %v %v", info, err)
	}
}

func TestServeConfig(t *testing.T) {
	t.Setenv("POSTGRES_URI", "postgres://db/x")
	t.Setenv("CONTROL_URL", "http://parallelpreview:8080/")
	t.Setenv("APP_URL", "http://localhost:9000/")
	c, err := serveConfigFromEnv()
	if err != nil || c.appURL != "http://localhost:9000" || c.controlURL != "http://parallelpreview:8080" || c.boxDomain != "localhost" {
		t.Fatalf("%+v %v", c, err)
	}
	if got := boxPages(c.appURL).URL("b1-key.localhost"); got != "http://b1-key.localhost:9000" {
		t.Fatalf("box page: %s", got)
	}
	t.Setenv("APP_URL", "https://app.example.com")
	t.Setenv("BOX_DOMAIN", "Boxes.example.com")
	if c, err = serveConfigFromEnv(); err != nil || c.boxDomain != "boxes.example.com" {
		t.Fatalf("%+v %v", c, err)
	}
	if got := boxPages(c.appURL).URL("b1-key." + c.boxDomain); got != "https://b1-key.boxes.example.com" {
		t.Fatalf("box page: %s", got)
	}
	t.Setenv("BOX_DOMAIN", "https://boxes.example.com")
	if _, err := serveConfigFromEnv(); err == nil {
		t.Fatal("an address was accepted as the box domain")
	}
	t.Setenv("BOX_DOMAIN", "")
	t.Setenv("APP_URL", "localhost:9000")
	if _, err := serveConfigFromEnv(); err == nil {
		t.Fatal("an address without a scheme was accepted")
	}
	t.Setenv("CONTROL_URL", "")
	if _, err := serveConfigFromEnv(); err == nil {
		t.Fatal("serve started without the address boxes use")
	}
}

func TestBoxesAndPeopleGetTheirOwnFileAddress(t *testing.T) {
	files, err := newDiskFiles(t.TempDir(), "http://localhost:8080", []byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	person, _ := files.PresignGet(context.Background(), "a/b", time.Hour)
	box, _ := files.at("http://parallelpreview:8080").PresignGet(context.Background(), "a/b", time.Hour)
	if !strings.HasPrefix(person, "http://localhost:8080/v1/") || !strings.HasPrefix(box, "http://parallelpreview:8080/v1/") {
		t.Fatalf("%s %s", person, box)
	}
}
