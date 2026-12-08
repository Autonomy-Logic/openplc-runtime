// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package program

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// ErrRequestTooLarge is werkzeug's RequestEntityTooLarge, raised while the request body is read.
var ErrRequestTooLarge = errors.New("413 Request Entity Too Large: The data value transmitted exceeds the capacity limit.")

// FilePart is one file part of the upload, spooled to a temporary file.
type FilePart struct {
	Path     string
	Size     int64 // bytes kept in Path
	Declared int64 // the part's Content-Length header, 0 when absent (FileStorage.content_length)
}

// Form is what flask.request gives the upload: files["file"], files["snapshot"],
// form["snapshot_metadata"] and args["clean"].
type Form struct {
	File             *FilePart
	Snapshot         *FilePart // at most MaxSnapshotBytes+1 bytes are kept
	SnapshotMetadata *string
	Clean            bool
	temp             []string
}

// Close removes the temporary files.
func (f *Form) Close() {
	for _, path := range f.temp {
		_ = os.Remove(path)
	}
}

// FormSource parses the upload form on first use, the way request.files does.
type FormSource func() (*Form, error)

// RequestForm parses r as werkzeug does with Flask 3.1 defaults: the body is capped at
// MaxContentLength, a field at 500 000 bytes and the form at 1000 parts (ErrRequestTooLarge);
// a body that is not well-formed multipart gives an empty form.
func RequestForm(w http.ResponseWriter, r *http.Request) (*Form, error) {
	form := &Form{Clean: firstQuery(r, "clean") == "1"}
	if r.ContentLength > MaxContentLength {
		return form, ErrRequestTooLarge
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return form, nil
	}
	body := http.MaxBytesReader(w, r.Body, MaxContentLength)
	switch {
	case mediaType == "application/x-www-form-urlencoded":
		if r.ContentLength > maxFormMemorySize {
			return form, ErrRequestTooLarge
		}
		return form, nil
	case mediaType != "multipart/form-data" || params["boundary"] == "":
		return form, nil
	}
	err = form.readParts(multipart.NewReader(body, params["boundary"]))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge) || errors.Is(err, ErrRequestTooLarge):
		form.Close()
		return &Form{Clean: form.Clean}, ErrRequestTooLarge
	case err != nil && isOSError(err):
		form.Close()
		return &Form{Clean: form.Clean}, err
	case err != nil:
		form.Close()
		return &Form{Clean: form.Clean}, nil
	}
	return form, nil
}

func firstQuery(r *http.Request, key string) string {
	values := r.URL.Query()[key]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (f *Form) readParts(reader *multipart.Reader) error {
	for parts := 0; ; parts++ {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if parts >= maxFormParts {
			return ErrRequestTooLarge
		}
		_, params, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		name := params["name"]
		_, isFile := params["filename"]
		if !isFile {
			if _, ok := params["filename*"]; ok {
				isFile = true
			}
		}
		if err := f.readPart(part, name, isFile); err != nil {
			return err
		}
	}
}

func (f *Form) readPart(part *multipart.Part, name string, isFile bool) error {
	if !isFile {
		value, err := io.ReadAll(io.LimitReader(part, maxFormMemorySize+1))
		if err != nil {
			return err
		}
		if len(value) > maxFormMemorySize {
			return ErrRequestTooLarge
		}
		if name == "snapshot_metadata" && f.SnapshotMetadata == nil {
			text := replaceInvalidUTF8(value)
			f.SnapshotMetadata = &text
		}
		return nil
	}
	switch {
	case name == "file" && f.File == nil:
		spooled, err := f.spool(part, -1)
		f.File = spooled
		return err
	case name == "snapshot" && f.Snapshot == nil:
		spooled, err := f.spool(part, MaxSnapshotBytes+1)
		f.Snapshot = spooled
		return err
	}
	_, err := io.Copy(io.Discard, part)
	return err
}

// spool writes the part to a temporary file, keeping at most limit bytes when limit >= 0.
func (f *Form) spool(part *multipart.Part, limit int64) (*FilePart, error) {
	tmp, err := os.CreateTemp("", "openplc-upload-*")
	if err != nil {
		return nil, err
	}
	f.temp = append(f.temp, tmp.Name())
	declared, _ := strconv.ParseInt(strings.TrimSpace(part.Header.Get("Content-Length")), 10, 64)
	spooled := &FilePart{Path: tmp.Name(), Declared: declared}
	var src io.Reader = part
	if limit >= 0 {
		src = io.LimitReader(part, limit)
	}
	spooled.Size, err = io.Copy(tmp, src)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return spooled, err
	}
	_, err = io.Copy(io.Discard, part)
	return spooled, err
}
