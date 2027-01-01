// Package api writes and reads JSON in the groot shell's wire contract,
// the one the vendored web/vendor/groot/shell API client expects:
//
//	2xx      {"success": true, "data": <payload>}
//	4xx/5xx  {"success": false, "error": {"code": "...", "message": "..."}}
//
// A 401 with code SESSION_INVALID signs the browser out.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Error codes the shell knows by name.
const (
	CodeBadRequest     = "BAD_REQUEST"
	CodeForbidden      = "FORBIDDEN"
	CodeNotFound       = "NOT_FOUND"
	CodeRateLimited    = "RATE_LIMITED"
	CodeSessionInvalid = "SESSION_INVALID"
	CodeInternal       = "INTERNAL_ERROR"
)

// MaxBodyBytes is the largest request body Decode reads.
const MaxBodyBytes = 1 << 20

// OK writes a success envelope.
func OK(w http.ResponseWriter, status int, data any) {
	write(w, status, okBody{Data: data, Success: true})
}

// The envelopes as structs: encoding one costs less than a map, and the
// keys stay in the order a map's sorted keys had.
type okBody struct {
	Data    any  `json:"data"`
	Success bool `json:"success"`
}

type failBody struct {
	Error   failError `json:"error"`
	Success bool      `json:"success"`
}

type failError struct {
	Code    string `json:"code"`
	Details any    `json:"details,omitempty"`
	Message string `json:"message"`
}

// Fail writes an error envelope (groot's fail()).
func Fail(w http.ResponseWriter, status int, code, message string) {
	write(w, status, failBody{Error: failError{Code: code, Message: message}})
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ErrBodyTooLarge is returned by Decode for a body over MaxBodyBytes.
var ErrBodyTooLarge = errors.New("request body is larger than 1 MB")

// Decode reads a JSON request body into out. An empty body leaves out as
// it is. Unknown fields are refused, so a typo in a field name is an error
// rather than a silently ignored value.
func Decode(r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(raw) > MaxBodyBytes {
		return ErrBodyTooLarge
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("body is not valid JSON for this request: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("body is not valid JSON for this request: more than one value")
	}
	return nil
}

// SameOrigin reports whether a state-changing request came from this
// site. A browser marks cross-site requests with Sec-Fetch-Site (or at
// least Origin); refusing them is the second layer of CSRF defence behind
// SameSite=Lax session cookies. GET, HEAD and OPTIONS always pass, and so
// does a client that sends neither header (curl, a CLI): it carries no
// ambient browser cookie to abuse.
func SameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin" || site == "none"
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && u.Host == r.Host
	}
	return true
}

// Raw writes v as JSON without the envelope (health probes, OAuth and
// other wire formats a standard fixes).
func Raw(w http.ResponseWriter, status int, v any) { write(w, status, v) }

// Time is a time that encodes as JavaScript's Date.toISOString()
// ("2026-01-02T03:04:05.000Z"), the form groot's JSON dates take.
type Time struct{ time.Time }

// JSTime formats t as Date.toISOString() does.
func JSTime(t time.Time) string { return string(appendJSTime(make([]byte, 0, 27), t)) }

// appendJSTime appends t as Date.toISOString() prints it:
// "2026-01-02T03:04:05.000Z", and a year outside 0 to 9999 with a sign and
// six digits ("+010000-…", "-000001-…"). The digits are written one by
// one: a list of todos encodes two or three of these per row, and
// time.AppendFormat parses its layout each time.
func appendJSTime(b []byte, t time.Time) []byte {
	u := t.UTC()
	year, month, day := u.Date()
	switch {
	case year < 0:
		b = append(b, '-', byte('0'+(-year)/100000%10), byte('0'+(-year)/10000%10))
		year = -year
	case year > 9999:
		b = append(b, '+', byte('0'+year/100000%10), byte('0'+year/10000%10))
	}
	hour, minute, sec := u.Clock()
	ms := u.Nanosecond() / 1e6
	return append(b,
		byte('0'+year/1000%10), byte('0'+year/100%10), byte('0'+year/10%10), byte('0'+year%10), '-',
		byte('0'+int(month)/10), byte('0'+int(month)%10), '-',
		byte('0'+day/10), byte('0'+day%10), 'T',
		byte('0'+hour/10), byte('0'+hour%10), ':',
		byte('0'+minute/10), byte('0'+minute%10), ':',
		byte('0'+sec/10), byte('0'+sec%10), '.',
		byte('0'+ms/100), byte('0'+ms/10%10), byte('0'+ms%10), 'Z')
}

// MillisTime is the Time of a Unix-milliseconds column.
func MillisTime(ms int64) Time { return Time{time.UnixMilli(ms).UTC()} }

// MarshalJSON encodes t as Date.toISOString() does.
func (t Time) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 32)
	b = append(b, '"')
	b = appendJSTime(b, t.Time)
	return append(b, '"'), nil
}

// UnmarshalJSON reads any RFC 3339 time.
func (t *Time) UnmarshalJSON(b []byte) error { return t.Time.UnmarshalJSON(b) }

// Scan reads a Unix-milliseconds column (groot's timestamp form).
func (t *Time) Scan(v any) error {
	switch x := v.(type) {
	case int64:
		*t = MillisTime(x)
	case nil:
		*t = Time{}
	default:
		return fmt.Errorf("api.Time: cannot scan %T (want Unix milliseconds)", v)
	}
	return nil
}
