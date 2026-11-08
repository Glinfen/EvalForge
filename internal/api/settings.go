package api

import (
	"embed"
	"github.com/gin-gonic/gin"
	"net/http"
)

//go:embed settings.html settings.js settings.css
var settingsFiles embed.FS

// Public static shell; all catalog data is fetched through authenticated v2 API.
func registerSettings(router *gin.Engine) {
	for path, name := range map[string]string{"/settings": "settings.html", "/settings/catalog.js": "settings.js", "/settings/catalog.css": "settings.css"} {
		router.GET(path, func(c *gin.Context) {
			raw, _ := settingsFiles.ReadFile(name)
			mime := "text/html; charset=utf-8"
			if name == "settings.js" {
				mime = "text/javascript; charset=utf-8"
			}
			if name == "settings.css" {
				mime = "text/css; charset=utf-8"
			}
			c.Header("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			c.Header("Cache-Control", "no-store")
			c.Header("X-Content-Type-Options", "nosniff")
			c.Data(http.StatusOK, mime, raw)
		})
	}
}
