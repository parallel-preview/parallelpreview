// Package adapter carries the parts of the local adapter that the parallelpreview command runs itself.
package adapter

import _ "embed"

// TwinCapture is twin-capture.mjs: `node twin-capture.mjs --print` prints the review twin's material from this
// computer (the review reports you sent, and what you typed to Claude Code and Codex) as JSON lines, sending nothing.
//
//go:embed twin-capture.mjs
var TwinCapture []byte
