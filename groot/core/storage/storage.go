// Package storage is groot's file storage (packages/core/src/storage and
// docs/features/storage.md) in Go: an object-store contract (Adapter), a
// local-disk adapter (Local) and an in-memory one (Memory), the service
// the routes use (Service), and the routes themselves. Storage keeps no
// database rows.
//
// Routes, under {prefix}/storage, behind the session guard and the storage
// rate limit (uploads also pass the upload limit and the upload size limit,
// config.Storage.MaxUploadBytes):
//
//	GET    /files?folder=docs/              one folder level → [FileInfo], folders first
//	POST   /files/upload                    multipart: "file" (≤ 50), "folder" → {uploadedFiles, failedFiles}
//	GET    /files/download?filePath=…       the bytes, inline (active content as an attachment)
//	DELETE /files                           {filePaths} → 204; missing files are ignored
//	PUT    /files/rename                    {oldPath, newPath} → {newPath}
//	POST   /folders                         {folderPath} → {folderPath: "a/b/"}; writes a .keep marker
//	GET    /folders/download?folderPath=…   the folder as a stored ZIP with an exact Content-Length
//	DELETE /folders/{folderPath...}         every object under the prefix → {deletedCount}
//
// Storage is one shared namespace: any signed-in user reaches every file.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/ashiknesin/groot-go/groot/core/api"
)

// ErrNotFound is returned (wrapped) for a key that holds no object.
var ErrNotFound = errors.New("storage: object not found")

// ErrNameTaken is returned (wrapped) by an adapter that keeps objects as
// files, when a key needs a folder where a file is or a file where a
// folder is: "notes/a.txt" beside a file "notes". It is a 409.
var ErrNameTaken error = api.Conflict("A file and a folder cannot have the same name")

// ErrInvalidKey is returned (wrapped) for a key that is not a clean
// "/"-separated path (see ValidKey). It is a 400, the one the routes give.
var ErrInvalidKey error = api.BadRequest("Invalid file path")

// MaxListLimit is the most entries one List page returns, and the default.
const MaxListLimit = 1000

// Object describes a stored object.
type Object struct {
	Key          string
	Size         int64
	ContentType  string
	LastModified *time.Time // nil when unknown
}

// ListOptions selects a page of keys.
type ListOptions struct {
	// Prefix: only keys that start with it.
	Prefix string
	// Delimiter "/" lists one folder level: the objects directly under
	// Prefix plus the sub-prefixes below it. Empty lists every key.
	Delimiter string
	// Cursor is the previous page's Cursor ("" for the first page).
	Cursor string
	// Limit bounds objects plus prefixes in the page; 0 means MaxListLimit,
	// and larger values are capped to it.
	Limit int
}

// ListResult is one page of a listing.
type ListResult struct {
	Objects []Object
	// Prefixes are the sub-folders (only with a Delimiter), each ending with it.
	Prefixes []string
	// Cursor is set only when more entries exist.
	Cursor string
}

// Adapter is the storage contract (groot's StorageAdapter). Keys are
// "/"-separated paths with no leading or trailing "/"; folders are common
// prefixes. Put creates or replaces and returns what Head reports after.
// Open and Head return ErrNotFound for a missing key. Delete ignores
// missing keys. List walks keys in ascending byte order. Copy replaces
// `to` with the bytes and content type of `from`, and returns ErrNotFound
// when `from` is missing. ContentType is the one given to Put, else
// application/octet-stream; adapters without a metadata store (Local)
// derive it from the key's extension.
type Adapter interface {
	Name() string
	Put(ctx context.Context, key string, body io.Reader, contentType string) (Object, error)
	// Open streams the object's bytes; the caller closes the reader.
	Open(ctx context.Context, key string) (io.ReadCloser, Object, error)
	Head(ctx context.Context, key string) (Object, error)
	Delete(ctx context.Context, keys []string) error
	List(ctx context.Context, opts ListOptions) (ListResult, error)
	Copy(ctx context.Context, from, to string) error
}

// ReadAll returns an object's bytes (groot's adapter.get).
func ReadAll(ctx context.Context, a Adapter, key string) ([]byte, Object, error) {
	rc, obj, err := a.Open(ctx, key)
	if err != nil {
		return nil, Object{}, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return b, obj, err
}

func isSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "\\\x00") && !isTempName(s)
}

// isTempName reports whether s is a name Local gives a file while it is
// being written: "." + 16 hex digits + ".tmp". No object may have one.
func isTempName(s string) bool {
	if len(s) != 21 || s[0] != '.' || s[17:] != ".tmp" {
		return false
	}
	for _, c := range s[1:17] {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// ValidKey reports whether key is a clean object path such as
// "docs/report.pdf": no leading, trailing or doubled "/", no "." or ".."
// segment, no "\" or NUL byte (no file system stores one), and no
// segment that is the name of an upload in progress (isTempName).
func ValidKey(key string) bool {
	for _, seg := range strings.Split(key, "/") {
		if !isSegment(seg) {
			return false
		}
	}
	return true
}

func checkKey(key string) error {
	if !ValidKey(key) {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	return nil
}

// listKeys pages over a full key set, for adapters that can enumerate
// every key (Memory, Local). The cursor is the page's last entry, so the
// next page starts strictly after it.
func listKeys(keys []string, opts ListOptions) (objects, prefixes []string, cursor string, err error) {
	limit := opts.Limit
	if limit < 0 {
		return nil, nil, "", fmt.Errorf("storage: list limit must be at least 1, got %d", limit)
	}
	if limit == 0 || limit > MaxListLimit {
		limit = MaxListLimit
	}
	isPrefix := map[string]bool{}
	for _, k := range keys {
		if !strings.HasPrefix(k, opts.Prefix) {
			continue
		}
		i := -1
		if opts.Delimiter != "" {
			i = strings.Index(k[len(opts.Prefix):], opts.Delimiter)
		}
		if i < 0 {
			isPrefix[k] = false
		} else {
			isPrefix[k[:len(opts.Prefix)+i+len(opts.Delimiter)]] = true
		}
	}
	var remaining []string
	for entry := range isPrefix {
		if opts.Cursor == "" || entry > opts.Cursor {
			remaining = append(remaining, entry)
		}
	}
	sort.Strings(remaining)
	page := remaining
	if len(page) > limit {
		page = page[:limit]
		cursor = page[len(page)-1]
	}
	for _, entry := range page {
		if isPrefix[entry] {
			prefixes = append(prefixes, entry)
		} else {
			objects = append(objects, entry)
		}
	}
	return objects, prefixes, cursor, nil
}

const octetStream = "application/octet-stream"

var extensionTypes = map[string]string{
	"pdf":  "application/pdf",
	"json": "application/json",
	"csv":  "text/csv",
	"txt":  "text/plain",
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"png":  "image/png",
	"gif":  "image/gif",
	"svg":  "image/svg+xml",
	"html": "text/html",
	"xml":  "application/xml",
}

// ContentTypeOf derives a content type from a file name's extension
// (groot's getContentType): a short fixed list, else octet-stream.
func ContentTypeOf(name string) string {
	ext := name[strings.LastIndex(name, ".")+1:]
	if t, ok := extensionTypes[strings.ToLower(ext)]; ok {
		return t
	}
	return octetStream
}
