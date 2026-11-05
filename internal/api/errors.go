package api

import (
	"errors"
	"net/http"

	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

type Problem struct {
	huma.ErrorModel
	Code string `json:"code" doc:"Stable application error code"`
}

func defaultCode(status int) string {
	switch status {
	case 400:
		return "invalid_request"
	case 401:
		return "unauthorized"
	case 404:
		return "not_found"
	case 409:
		return "conflict"
	case 413:
		return "body_too_large"
	case 422:
		return "invalid_input"
	case 503:
		return "dependency_unavailable"
	default:
		return "internal_error"
	}
}

func newProblem(status int, code, message string) *Problem {
	return &Problem{ErrorModel: huma.ErrorModel{Status: status, Title: http.StatusText(status), Detail: message}, Code: code}
}

// Huma explicitly provides this application-wide factory hook. Set it once
// at package initialization, never while concurrent servers handle requests.
func init() {
	huma.NewError = func(status int, message string, errs ...error) huma.StatusError {
		p := newProblem(status, defaultCode(status), message)
		for _, err := range errs {
			var detail huma.ErrorDetailer
			if errors.As(err, &detail) {
				d := detail.ErrorDetail()
				p.Errors = append(p.Errors, &huma.ErrorDetail{Message: d.Message, Location: d.Location})
			}
		}
		return p
	}
}
func apiError(err error) error {
	if err == nil {
		return nil
	}
	var app *service.Error
	if errors.As(err, &app) {
		return newProblem(app.Status, app.Code, app.Message)
	}
	return newProblem(503, "dependency_unavailable", "service dependency unavailable")
}
