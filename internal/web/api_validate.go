package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"

	"quiz.com/internal/api"
)

// maxAPIBodyBytes caps a request body. The only body is {"answer": "..."},
// so this is far above any real request.
const maxAPIBodyBytes = 4 << 10

// probeMethods are the methods tried when building a 405's Allow header.
var probeMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// newAPIValidator returns middleware that checks each request against the
// embedded OpenAPI spec before it reaches the generated handlers:
//
//   - a path the spec does not define gets 404, a method it does not define
//     gets 405 with an Allow header;
//   - a body over maxAPIBodyBytes gets 413;
//   - an operation that takes a body gets 415 unless the body is JSON, and
//     400 unless it is exactly one JSON value;
//   - anything else the spec rejects, such as a malformed quiz ID or an
//     answer that is missing or not a string, gets 400.
//
// Every error body is JSON with a fixed message. The validator's own error
// text is not sent, since it can echo the client's input.
func newAPIValidator() (func(http.Handler) http.Handler, error) {
	spec, err := api.GetSpec()
	if err != nil {
		return nil, fmt.Errorf("load API spec: %w", err)
	}
	router, err := legacy.NewRouter(spec)
	if err != nil {
		return nil, fmt.Errorf("build API router: %w", err)
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			route, pathParams, err := findRoute(router, r)
			if err != nil {
				if allow := allowedMethods(router, r); len(allow) > 0 {
					w.Header().Set("Allow", strings.Join(allow, ", "))
					writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
					return
				}
				writeAPIError(w, http.StatusNotFound, "not found")
				return
			}

			// Label the operation for metrics before any rejection answers; only
			// spec-defined paths reach here, so no quiz ID enters a label.
			noteRoute(r, r.Method+" "+apiBaseURL+route.Path)

			if r.ContentLength > maxAPIBodyBytes {
				writeAPIError(w, http.StatusRequestEntityTooLarge, tooLargeMessage)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxAPIBodyBytes)

			if body := route.Operation.RequestBody; body != nil {
				if !acceptsContentType(body.Value, r) {
					writeAPIError(w, http.StatusUnsupportedMediaType, "request body must be application/json")
					return
				}
				if status, message, err := bufferJSONBody(r); err != nil {
					logValidationError(r.Method, route.Path, message, err)
					writeAPIError(w, status, message)
					return
				}
			} else if status, message, err := drainBody(r); err != nil {
				logValidationError(r.Method, route.Path, message, err)
				writeAPIError(w, status, message)
				return
			}

			input := &openapi3filter.RequestValidationInput{
				Request:    r,
				PathParams: pathParams,
				Route:      route,
				Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
			}
			if err := openapi3filter.ValidateRequest(r.Context(), input); err != nil {
				message := classifyValidationError(err)
				logValidationError(r.Method, route.Path, message, err)
				writeAPIError(w, http.StatusBadRequest, message)
				return
			}

			next.ServeHTTP(w, r)
		})
	}, nil
}

const tooLargeMessage = "request body is too large"

// findRoute looks up r in the spec. The legacy router also matches a path
// that is one segment short of a template ending in a parameter, such as
// /api/quizzes for /quizzes/{quizId}, so the segment counts must agree.
func findRoute(router routers.Router, r *http.Request) (*routers.Route, map[string]string, error) {
	route, pathParams, err := router.FindRoute(r)
	if err != nil {
		return nil, nil, err
	}
	path := strings.TrimPrefix(r.URL.Path, apiBaseURL)
	if strings.Count(path, "/") != strings.Count(route.Path, "/") {
		return nil, nil, &routers.RouteError{Reason: routers.ErrPathNotFound.Error()}
	}
	return route, pathParams, nil
}

// drainBody reads the rest of r's body, which is already capped at
// maxAPIBodyBytes, for an operation that declares none. MaxBytesReader only
// enforces its limit on reads, and a chunked body has no Content-Length to
// check up front, so without this read an oversized body would reach the
// handler unchecked. On failure it returns the status, the fixed message to
// send and the error to log.
func drainBody(r *http.Request) (int, string, error) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return http.StatusRequestEntityTooLarge, tooLargeMessage, err
		}
		return http.StatusBadRequest, "invalid request body", fmt.Errorf("read body: %w", err)
	}
	return 0, "", nil
}

// bufferJSONBody reads r's body, which is already capped at maxAPIBodyBytes,
// and puts it back for the validator and handler. An empty body is left for
// the validator to reject. Neither the validator nor the generated decoder
// rejects data after the first JSON value, so that is checked here. On
// failure it returns the status, the fixed message to send and the error to
// log.
func bufferJSONBody(r *http.Request) (int, string, error) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return http.StatusRequestEntityTooLarge, tooLargeMessage, err
		}
		return http.StatusBadRequest, "invalid request body", fmt.Errorf("read body: %w", err)
	}
	if len(data) > 0 {
		// Unmarshal, unlike a Decoder, fails on data after the value.
		var value any
		if err := json.Unmarshal(data, &value); err != nil {
			return http.StatusBadRequest, "invalid request body", fmt.Errorf("decode body: %w", err)
		}
	}
	// Keep Body, GetBody and ContentLength consistent, so anything later that
	// rereads the body through GetBody gets the same bytes.
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	r.Body, _ = r.GetBody()
	r.ContentLength = int64(len(data))
	return 0, "", nil
}

// allowedMethods returns the methods the spec defines for r's path, or nil if
// it defines none. The legacy router reports a wrong method on a templated
// path as "path not found", so each method is tried in turn.
func allowedMethods(router routers.Router, r *http.Request) []string {
	var allow []string
	for _, method := range probeMethods {
		if method == r.Method {
			continue
		}
		probe := r.Clone(r.Context())
		probe.Method = method
		if _, _, err := findRoute(router, probe); err == nil {
			allow = append(allow, method)
		}
	}
	return allow
}

// acceptsContentType reports whether r's Content-Type, ignoring parameters
// such as charset, is one the request body declares.
func acceptsContentType(body *openapi3.RequestBody, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	_, ok := body.Content[mediaType]
	return ok
}

// classifyValidationError returns the fixed message for the part of the
// request that failed validation; every failure it can see is a 400.
func classifyValidationError(err error) string {
	var requestErr *openapi3filter.RequestError
	if errors.As(err, &requestErr) {
		switch {
		case requestErr.Parameter != nil && requestErr.Parameter.Name == "quizId":
			return "invalid quiz ID"
		case requestErr.Parameter != nil:
			return "invalid request parameter"
		case requestErr.RequestBody != nil:
			return "invalid request body"
		}
	}
	return "invalid request"
}

// logValidationError logs the route template, never the raw path, so a quiz
// ID stays out of the log. A parameter error's detail is not logged either,
// because it can quote the value, and a malformed ID may be close to a real
// one, such as an uppercased copy.
//
// The error text itself carries addresses: a body read that times out fails
// with "read tcp 127.0.0.1:port->127.0.0.1:port: i/o timeout", which names the
// client whose connection stalled. It goes through redactAddresses first, so
// those endpoints are replaced while everything else about the error survives.
func logValidationError(method, routePath, message string, err error) {
	var requestErr *openapi3filter.RequestError
	if errors.As(err, &requestErr) && requestErr.Parameter != nil {
		slog.Info("api: request rejected", "method", method, "route", routePath, "reason", message)
		return
	}
	slog.Info("api: request rejected", "method", method, "route", routePath, "reason", message,
		"err", redactAddresses(err.Error()))
}
