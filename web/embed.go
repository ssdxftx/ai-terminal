package web

import "embed"

// FS holds the panel's static assets, embedded into the binary.
//
//go:embed index.html app.js style.css
var FS embed.FS
