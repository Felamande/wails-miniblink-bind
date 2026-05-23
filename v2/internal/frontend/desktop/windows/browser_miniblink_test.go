//go:build windows && miniblink
// +build windows,miniblink

package windows

import (
	"net/http"
	"testing"

	"github.com/wailsapp/wails/v2/pkg/assetserver"
)

func TestMiniblinkResponseMIMEType(t *testing.T) {
	tests := []struct {
		name     string
		urlPath  string
		header   http.Header
		body     []byte
		expected string
	}{
		{
			name:     "falls back to javascript MIME type from js path",
			urlPath:  "/assets/index.js",
			header:   http.Header{},
			body:     []byte(`import "./chunk.js";`),
			expected: "text/javascript",
		},
		{
			name:     "replaces octet stream with javascript MIME type from mjs path",
			urlPath:  "/assets/chunk.mjs",
			header:   http.Header{assetserver.HeaderContentType: []string{"application/octet-stream"}},
			body:     []byte(`export const value = 1;`),
			expected: "text/javascript",
		},
		{
			name:     "normalizes explicit html MIME type",
			urlPath:  "/",
			header:   http.Header{assetserver.HeaderContentType: []string{"text/html; charset=utf-8"}},
			body:     []byte(`<script type="module" src="/assets/index.js"></script>`),
			expected: "text/html",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := miniblinkResponseMIMEType(test.urlPath, test.header, test.body)
			if actual != test.expected {
				t.Fatalf("expected %q, got %q", test.expected, actual)
			}
		})
	}
}

func TestMiniblinkAssetFilename(t *testing.T) {
	tests := map[string]string{
		"":                    "index.html",
		"/":                   "index.html",
		"/assets/index.js":    "assets/index.js",
		"/nested/path/":       "nested/path/index.html",
		"/nested/../index.js": "index.js",
	}

	for urlPath, expected := range tests {
		if actual := miniblinkAssetFilename(urlPath); actual != expected {
			t.Fatalf("miniblinkAssetFilename(%q): expected %q, got %q", urlPath, expected, actual)
		}
	}
}

func TestMiniblinkEvalQueueWaitsForRuntimeReady(t *testing.T) {
	backend := &miniblinkBackend{}

	if !backend.queueEvalUntilRuntimeReady("first") {
		t.Fatal("expected script to be queued before runtime ready")
	}

	pending := backend.markRuntimeReady()
	if len(pending) != 1 || pending[0] != "first" {
		t.Fatalf("expected queued script to flush on runtime ready, got %#v", pending)
	}

	if backend.queueEvalUntilRuntimeReady("second") {
		t.Fatal("expected script not to be queued after runtime ready")
	}

	backend.resetRuntimeReady()
	if !backend.queueEvalUntilRuntimeReady("third") {
		t.Fatal("expected script to be queued after runtime reset")
	}
}
