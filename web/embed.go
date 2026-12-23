package web

import "embed"

//go:embed index.html settings.html watch.html app.js settings.js watch.js ui.js style.css assets/*
var FS embed.FS
