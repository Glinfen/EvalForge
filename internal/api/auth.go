package api

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
)

const MaxBodyBytes = 64 * 1024

func writeProblem(c *gin.Context, p *Problem) {
	c.Header("Content-Type", "application/problem+json")
	c.AbortWithStatusJSON(p.Status, p)
}

func businessMiddleware(token string) gin.HandlerFunc {
	expected := sha256.Sum256([]byte(token))
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if path != "/api/v1" && !strings.HasPrefix(path, "/api/v1/") && path != "/api/v2" && !strings.HasPrefix(path, "/api/v2/") {
			c.Next()
			return
		}
		values := c.Request.Header.Values("Authorization")
		c.Header("Cache-Control", "no-store")
		provided := ""
		if len(values) == 1 && strings.HasPrefix(values[0], "Bearer ") {
			provided = strings.TrimPrefix(values[0], "Bearer ")
		}
		actual := sha256.Sum256([]byte(provided))
		if provided == "" || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			c.Header("WWW-Authenticate", "Bearer")
			writeProblem(c, newProblem(401, "unauthorized", "valid Bearer token required"))
			return
		}
		if c.Request.Body != nil {
			original := c.Request.Body
			defer original.Close()
			if c.Request.ContentLength > MaxBodyBytes {
				writeProblem(c, newProblem(413, "body_too_large", "JSON body exceeds 64 KiB"))
				return
			}
			data, err := io.ReadAll(io.LimitReader(original, MaxBodyBytes+1))
			if err != nil {
				writeProblem(c, newProblem(400, "invalid_request", "cannot read request body"))
				return
			}
			if len(data) > MaxBodyBytes {
				writeProblem(c, newProblem(413, "body_too_large", "JSON body exceeds 64 KiB"))
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(data))
		}
		c.Next()
	}
}
