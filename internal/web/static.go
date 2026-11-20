package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"

	"github.com/dusaan-m/svila-export/internal/web/views"
)

//go:embed static/* static/icons/* static/vendor/*
var StaticFS embed.FS

var staticAssetVersion string

func init() {
	h := sha256.New()
	for _, name := range []string{"static/app.css", "static/app.js", "static/manifest.json"} {
		if data, err := fs.ReadFile(StaticFS, name); err == nil {
			_, _ = h.Write([]byte(name))
			_, _ = h.Write(data)
		}
	}
	staticAssetVersion = hex.EncodeToString(h.Sum(nil))[:12]
	views.AssetVersion = staticAssetVersion
}
