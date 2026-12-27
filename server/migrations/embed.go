// Package migrations holds the core schema: NNN_name.sql, numbered from 001 without gaps.
// A file that has been pushed is never edited; change a table by adding the next file.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
