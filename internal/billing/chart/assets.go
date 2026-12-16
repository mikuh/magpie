// Package chart serves the same statement chart in both billing consoles.
package chart

import (
	"bytes"
	_ "embed"
	"net/http"
	"time"
)

//go:embed trend.js
var script []byte

//go:embed trend.css
var style []byte

func Script(w http.ResponseWriter, r *http.Request) {
	serve(w, r, "trend.js", "text/javascript", script)
}

func Style(w http.ResponseWriter, r *http.Request) {
	serve(w, r, "trend.css", "text/css", style)
}

func serve(w http.ResponseWriter, r *http.Request, name, typ string, data []byte) {
	w.Header().Set("Content-Type", typ+"; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
