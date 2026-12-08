// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package accounts

import (
	"bytes"
	"encoding/json"
	"errors"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// maxBodyBytes bounds the JSON bodies of these routes.
const maxBodyBytes = 1 << 20

// Reply is the answer of a use case: a JSON body, or a Werkzeug error page when page is set.
type Reply struct {
	Status     int
	Body       any
	RetryAfter int
	page       string
}

func msg(status int, message string) Reply {
	return Reply{Status: status, Body: map[string]string{"msg": message}}
}

func werkzeugError(status int, description string) Reply {
	return Reply{Status: status, page: description}
}

// internalError is Flask's answer to an unhandled exception.
func internalError() Reply {
	return werkzeugError(http.StatusInternalServerError,
		"The server encountered an internal error and was unable to complete your request. "+
			"Either the server is overloaded or there is an error in the application.")
}

func notFound() Reply {
	return werkzeugError(http.StatusNotFound,
		"The requested URL was not found on the server. If you entered the URL manually please check your spelling and try again.")
}

func (reply Reply) write(w http.ResponseWriter) {
	if reply.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(reply.RetryAfter))
	}
	if reply.page == "" {
		httpx.JSON(w, reply.Status, reply.Body)
		return
	}
	name := http.StatusText(reply.Status)
	if reply.Status == http.StatusRequestEntityTooLarge {
		name = "Request Entity Too Large"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(reply.Status)
	_, _ = io.WriteString(w, "<!doctype html>\n<html lang=en>\n<title>"+strconv.Itoa(reply.Status)+" "+name+
		"</title>\n<h1>"+name+"</h1>\n<p>"+html.EscapeString(reply.page)+"</p>\n")
}

// Body is a request body read for Flask's request.get_json.
type Body struct {
	raw      []byte
	isJSON   bool
	tooLarge bool
}

// ReadBody reads at most maxBodyBytes of r's body.
func ReadBody(w http.ResponseWriter, r *http.Request) Body {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	body := Body{isJSON: mediaType == "application/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	body.tooLarge = errors.As(err, &tooLarge)
	body.raw = raw
	return body
}

// JSONBody is a Body holding raw, for use cases called without a request.
func JSONBody(raw string) Body { return Body{raw: []byte(raw), isJSON: true} }

// JSON is request.get_json(): the decoded value, or the error page Flask answers with.
func (b Body) JSON() (any, *Reply) {
	if b.tooLarge {
		reply := werkzeugError(http.StatusRequestEntityTooLarge, "The data value transmitted exceeds the capacity limit.")
		return nil, &reply
	}
	if !b.isJSON {
		reply := werkzeugError(http.StatusUnsupportedMediaType,
			"Did not attempt to load JSON data because the request Content-Type was not 'application/json'.")
		return nil, &reply
	}
	decoder := json.NewDecoder(bytes.NewReader(b.raw))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	if err == nil && decoder.More() {
		err = errors.New("extra data")
	}
	if err != nil {
		reply := werkzeugError(http.StatusBadRequest, "Failed to decode JSON object: "+err.Error())
		return nil, &reply
	}
	return value, nil
}

// Object is "request.get_json() or {}" followed by .get: a falsy body is {}, and a truthy body
// that is not an object fails like the AttributeError it raises in Python.
func (b Body) Object() (map[string]any, *Reply) {
	value, fail := b.JSON()
	if fail != nil {
		return nil, fail
	}
	if !truthy(value) {
		return map[string]any{}, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		reply := internalError()
		return nil, &reply
	}
	return object, nil
}

// Silent is request.get_json(silent=True): nil when the body is not JSON.
func (b Body) Silent() any {
	if !b.isJSON || b.tooLarge {
		return nil
	}
	value, fail := b.JSON()
	if fail != nil {
		return nil
	}
	return value
}

// truthy is Python's truth value of a decoded JSON value.
func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// remoteAddr is Flask's request.remote_addr: the peer address without its port.
func remoteAddr(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// userIDParam is Werkzeug's int converter: digits only, otherwise the route does not match.
func userIDParam(r *http.Request) (int64, bool) {
	raw := r.PathValue("user_id")
	if raw == "" || strings.Trim(raw, "0123456789") != "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil
}
