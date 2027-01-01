package logger

import "strings"

// SecretKeys are the field names (case-insensitive) whose values are
// always replaced by "[REDACTED]", whoever logs them (groot's
// SECRET_KEYS). For a dotted key the last segment counts. groot masks
// strings; here a value of any kind is masked, because Go holds an HTTP
// header as a list (logging r.Header would print Authorization) and a
// one-time code is often a number.
var SecretKeys = map[string]bool{
	"password": true, "secret": true, "cvc": true, "cvv": true,
	"cardnumber": true, "totp": true, "otp": true, "authorization": true,
}

// Redacted replaces a secret-named field.
const Redacted = "[REDACTED]"

const maxRedactDepth = 8

func isSecretKey(key string) bool {
	if i := strings.LastIndexByte(key, '.'); i >= 0 {
		key = key[i+1:]
	}
	return SecretKeys[strings.ToLower(key)]
}

// redact is groot's scrubValue: secret-named fields are masked and every
// string runs through scrub, to a depth of 8.
func redact(key string, v any, scrub func(string) string, depth int) any {
	if v != nil && isSecretKey(key) {
		return Redacted
	}
	switch t := v.(type) {
	case string:
		return scrub(t)
	case map[string]any:
		if depth > maxRedactDepth {
			return t
		}
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = redact(k, item, scrub, depth+1)
		}
		return out
	case []any:
		if depth > maxRedactDepth {
			return t
		}
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = redact("", item, scrub, depth+1)
		}
		return out
	}
	return v
}
