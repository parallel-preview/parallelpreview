package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// secrets are what the server makes for itself on its first start and keeps in its data folder.
type secrets struct {
	// OwnerToken signs the person this server belongs to in (Authorization: Bearer).
	OwnerToken string `json:"ownerToken"`
	// InternalToken lets the box host, which shares the data folder, register with the server.
	InternalToken string `json:"internalToken"`
	// SigningSecret signs box, file and takeover links; SecretsKey encrypts what the person stores for boxes.
	SigningSecret string `json:"signingSecret"`
	SecretsKey    string `json:"secretsKey"`
}

func dataDir() string { return envOr("DATA_DIR", "/data") }

func secretsPath() string { return filepath.Join(dataDir(), "secrets.json") }

// readSecrets reads what the server made; fs.ErrNotExist until its first start.
func readSecrets() (secrets, error) {
	var s secrets
	raw, err := os.ReadFile(secretsPath())
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, fmt.Errorf("%s: %w", secretsPath(), err)
	}
	if s.OwnerToken == "" || s.InternalToken == "" || s.SigningSecret == "" || s.SecretsKey == "" {
		return s, fmt.Errorf("%s is incomplete", secretsPath())
	}
	return s, nil
}

func ensureSecrets() (secrets, error) {
	s, err := readSecrets()
	if !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	s = secrets{OwnerToken: randomHex(), InternalToken: randomHex(), SigningSecret: randomHex(),
		SecretsKey: base64.StdEncoding.EncodeToString(randomBytes())}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return s, err
	}
	if err := os.MkdirAll(dataDir(), 0o700); err != nil {
		return s, err
	}
	tmp := secretsPath() + ".new"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return s, err
	}
	return s, os.Rename(tmp, secretsPath())
}

func randomBytes() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return b
}

func randomHex() string { return hex.EncodeToString(randomBytes()) }

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
