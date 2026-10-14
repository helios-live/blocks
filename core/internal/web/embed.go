// Package web holds the embedded desktop UI assets.
package web

import "embed"

//go:embed index.html style.css app.js highlight.js
var FS embed.FS
