// Package web contiene la UI estática de Kproxy.
package web

import "embed"

// FS contiene index.html.
//
//go:embed index.html
var FS embed.FS
