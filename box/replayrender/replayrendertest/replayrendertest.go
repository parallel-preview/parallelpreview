// Package replayrendertest is for tests that call replayrender: a real rrweb replay sample.
package replayrendertest

import (
	_ "embed"
	"os"
	"path/filepath"
	"testing"

	"github.com/parallel-preview/parallelpreview/box/replayrender"
)

// SampleGzip is an rrweb replay actually recorded by the product page's review toolbar (gzip; a Kyoto itinerary demo page, about 5 seconds, desktop 1279×799).
//
//go:embed replay-sample.json.gz
var SampleGzip []byte

// Sample is SampleGzip decompressed (a JSON array of rrweb events).
func Sample(t testing.TB) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "replay-sample.json.gz")
	if err := os.WriteFile(path, SampleGzip, 0o644); err != nil {
		t.Fatal(err)
	}
	events, err := replayrender.Gunzip(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return events
}
