/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Minimal hermetic in-memory S3-compatible HTTP server for air-gapped Kind E2E
// testing of Standby-side off-cluster DR archiving and Point-in-Time Recovery.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type storedObject struct {
	data         []byte
	etag         string
	lastModified time.Time
}

type memS3 struct {
	mu      sync.RWMutex
	objects map[string]storedObject
}

type listBucketResult struct {
	XMLName     xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name        string         `xml:"Name"`
	Prefix      string         `xml:"Prefix"`
	KeyCount    int            `xml:"KeyCount"`
	MaxKeys     int            `xml:"MaxKeys"`
	IsTruncated bool           `xml:"IsTruncated"`
	Contents    []listContents `xml:"Contents"`
}

type listContents struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int    `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

func (s *memS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if trimmed == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	bucket, key, hasSlash := strings.Cut(trimmed, "/")
	if !hasSlash || key == "" {
		if r.Method == http.MethodGet {
			s.handleList(w, r, bucket)
			return
		}
		if r.Method == http.MethodPut || r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	fullKey := bucket + "/" + key
	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, 256<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:16]) + `"`
		s.mu.Lock()
		s.objects[fullKey] = storedObject{data: body, etag: etag, lastModified: time.Now().UTC()}
		s.mu.Unlock()
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.mu.RLock()
		obj, ok := s.objects[fullKey]
		s.mu.RUnlock()
		if !ok {
			writeNoSuchKey(w, key)
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.lastModified.Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
	case http.MethodHead:
		s.mu.RLock()
		obj, ok := s.objects[fullKey]
		s.mu.RUnlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", obj.etag)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.lastModified.Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, fullKey)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *memS3) handleList(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix := r.URL.Query().Get("prefix")
	bucketPrefix := bucket + "/"
	s.mu.RLock()
	keys := make([]string, 0, len(s.objects))
	for fk := range s.objects {
		if rel, ok := strings.CutPrefix(fk, bucketPrefix); ok && strings.HasPrefix(rel, prefix) {
			keys = append(keys, rel)
		}
	}
	sort.Strings(keys)
	contents := make([]listContents, 0, len(keys))
	for _, k := range keys {
		obj := s.objects[bucketPrefix+k]
		contents = append(contents, listContents{
			Key:          k,
			LastModified: obj.lastModified.Format(time.RFC3339),
			ETag:         obj.etag,
			Size:         len(obj.data),
			StorageClass: "STANDARD",
		})
	}
	s.mu.RUnlock()

	res := listBucketResult{
		Name:        bucket,
		Prefix:      prefix,
		KeyCount:    len(contents),
		MaxKeys:     1000,
		IsTruncated: false,
		Contents:    contents,
	}
	out, err := xml.Marshal(res)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(out)
}

type s3Error struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
	Key     string   `xml:"Key"`
}

func writeNoSuchKey(w http.ResponseWriter, key string) {
	payload, err := xml.Marshal(s3Error{
		Code:    "NoSuchKey",
		Message: "not found",
		Key:     key,
	})
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(payload)
}

func main() {
	const addr = ":9000"
	srv := &http.Server{
		Addr:              addr,
		Handler:           &memS3{objects: make(map[string]storedObject)},
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Println("terzo-e2e-s3 listening on :9000")
	log.Fatal(srv.ListenAndServe())
}
