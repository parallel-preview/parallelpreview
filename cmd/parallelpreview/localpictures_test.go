package main

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/ai"
)

type seenRequest struct{ req ai.Request }

func (s *seenRequest) Prompt(_ context.Context, _ string, req ai.Request) (*ai.Result, error) {
	s.req = req
	return &ai.Result{}, nil
}

func TestPicturesOnThisComputerGoWithTheRequest(t *testing.T) {
	ctx := context.Background()
	files, err := newDiskFiles(t.TempDir(), "http://localhost:7373", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	const key = "tenants/t 1/boxes/b/twin/1.png"
	if err := files.Put(ctx, key, "image/png", []byte("picture")); err != nil {
		t.Fatal(err)
	}
	here, err := files.PresignGet(ctx, key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	model := &seenRequest{}
	sent := []string{here, "https://example.com/a.png", "data:image/png;base64,AAAA"}
	if _, err := withLocalPictures(model, files).Prompt(ctx, "m", ai.Request{Images: sent}); err != nil {
		t.Fatal(err)
	}
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("picture"))
	if got := model.req.Images; got[0] != want || got[1] != sent[1] || got[2] != sent[2] {
		t.Fatalf("images = %q", got)
	}
	if sent[0] != here {
		t.Fatal("the caller's list changed")
	}
	if withLocalPictures(nil, files) != nil {
		t.Fatal("no model stays no model")
	}
}
