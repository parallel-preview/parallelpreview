package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/parallel-preview/parallelpreview/server/ai"
)

// localPictures sends the pictures kept on this computer along with the request: a model provider cannot open an
// address on localhost.
type localPictures struct {
	ai.Client
	files *diskFiles
}

// withLocalPictures is client with this computer's pictures included; nil stays nil (no model).
func withLocalPictures(client ai.Client, files *diskFiles) ai.Client {
	if client == nil {
		return nil
	}
	return localPictures{client, files}
}

func (l localPictures) Prompt(ctx context.Context, member string, req ai.Request) (*ai.Result, error) {
	req.Images = slices.Clone(req.Images)
	for i, u := range req.Images {
		key, ok := l.files.keyOf(u)
		if !ok {
			continue
		}
		data, err := l.files.Get(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("picture for the model: %w", err)
		}
		kind, err := os.ReadFile(l.files.typeFile(key))
		if err != nil || !strings.HasPrefix(string(kind), "image/") {
			kind = []byte(http.DetectContentType(data))
		}
		req.Images[i] = "data:" + string(kind) + ";base64," + base64.StdEncoding.EncodeToString(data)
	}
	return l.Client.Prompt(ctx, member, req)
}

// keyOf is the key a URL of this store points at.
func (d *diskFiles) keyOf(u string) (string, bool) {
	rest, ok := strings.CutPrefix(u, d.baseURL+localFilesPath)
	if !ok {
		return "", false
	}
	rest, _, _ = strings.Cut(rest, "?")
	key, err := url.PathUnescape(rest)
	return key, err == nil
}
