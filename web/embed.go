// Package web holds Kproxy's static UI.
package web

import "embed"

// FS holds index.html.
//
//go:embed index.html
var FS embed.FS
