package app

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/go-wasmcontainers/engine/image"

	"github.com/cloud-boot/guest-init/internal/config"
)

// registry is the smallest OCI distribution server the tests need.
type registry struct {
	*httptest.Server

	mu    sync.Mutex
	blobs map[string][]byte // by digest
	types map[string]bool   // the digests served as manifests
	hits  map[string]int    // requests by path
	auth  []string          // the Authorization header of every request

	// basic is the "user:password" required, "" for an open registry. bearer
	// asks for it at a token endpoint instead of on every request.
	basic  string
	bearer bool
	// elsewhere, when set, redirects blob requests there.
	elsewhere string
}

func newRegistry(t testing.TB) *registry {
	t.Helper()
	r := &registry{blobs: map[string][]byte{}, types: map[string]bool{}, hits: map[string]int{}}
	r.Server = httptest.NewServer(r)
	t.Cleanup(r.Server.Close)
	return r
}

func (r *registry) host() string { return strings.TrimPrefix(r.URL, "http://") }

func (r *registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hits[req.URL.Path]++
	got := req.Header.Get("Authorization")
	r.auth = append(r.auth, got)
	if r.basic != "" {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(r.basic))
		switch {
		case r.bearer && req.URL.Path == "/token":
			if got != want {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"token":"t0ken"}`)
			return
		case r.bearer && got != "Bearer t0ken":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+r.URL+`/token",service="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		case !r.bearer && got != want:
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	p := strings.Split(req.URL.Path, "/")
	d := p[len(p)-1]
	b, ok := r.blobs[d]
	if !ok || !strings.HasPrefix(req.URL.Path, "/v2/") {
		http.NotFound(w, req)
		return
	}
	if r.elsewhere != "" && !r.types[d] {
		http.Redirect(w, req, r.elsewhere+req.URL.Path, http.StatusTemporaryRedirect)
		return
	}
	if r.types[d] {
		w.Header().Set("Content-Type", image.MediaTypeOCIManifest)
	}
	_, _ = w.Write(b)
}

func (r *registry) put(b []byte) image.Digest {
	d := image.FromBytes(b)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[string(d)] = b
	return d
}

// artifact is what push stored.
type artifact struct {
	manifest, config, layer image.Digest
	app                     config.App
}

// push stores a wasm artifact and returns the app that names it.
func (r *registry) push(layer []byte, layerType string) artifact {
	cfg := []byte(`{"architecture":"wasm","os":"wasip1"}`)
	cd, ld := r.put(cfg), r.put(layer)
	man := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"digest":%q,"size":%d},"layers":[{"mediaType":%q,"digest":%q,"size":%d}]}`,
		image.MediaTypeOCIManifest, image.MediaTypeWasmConfig, cd, len(cfg), layerType, ld, len(layer))
	md := r.put(man)
	r.mu.Lock()
	r.types[string(md)] = true
	r.mu.Unlock()
	return artifact{md, cd, ld, config.App{Name: "hello", Runtime: config.RuntimeWasm, Image: r.host() + "/demo/app@" + string(md)}}
}

func (r *registry) requests() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, v := range r.hits {
		n += v
	}
	return n
}

func (r *registry) blobRequests(d image.Digest) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hits["/v2/demo/app/blobs/"+string(d)]
}

func module(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".wasm")
	if err != nil {
		t.Fatal(err)
	}
	return b
}
