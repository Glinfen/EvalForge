// A small readiness probe for the scratch API image; no shell/curl dependency.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func main() {
	web := flag.Bool("check-web", false, "check installed static files without starting a server")
	metrics := flag.String("metrics", "", "probe a private metrics URL using the environment token")
	flag.Parse()
	if *web {
		root := os.Getenv("ACP_WEB_ROOT")
		if root == "" {
			root = "/opt/acp/web"
		}
		if info, err := os.Stat(filepath.Join(root, "index.html")); err != nil || !info.Mode().IsRegular() {
			os.Exit(1)
		}
		files, err := filepath.Glob(filepath.Join(root, "assets", "*.js"))
		if err != nil || len(files) == 0 {
			os.Exit(1)
		}
		fmt.Println("ui_prepared")
		return
	}
	client := http.Client{Timeout: 4 * time.Second}
	url := "http://127.0.0.1:8080/readyz"
	if *metrics != "" {
		url = *metrics
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		os.Exit(1)
	}
	if *metrics != "" {
		req.Header.Set("Authorization", "Bearer "+os.Getenv("ACP_API_TOKEN"))
	}
	r, err := client.Do(req)
	if err != nil {
		os.Exit(1)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		os.Exit(1)
	}
	if *metrics != "" {
		_, _ = io.Copy(os.Stdout, io.LimitReader(r.Body, 1024*1024))
	}
}
