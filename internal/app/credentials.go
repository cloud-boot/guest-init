package app

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/cloud-boot/guest-init/internal/config"
)

const maxCredentials = 64 << 10

// loadCredentials reads the "auths" table of a Docker config.json: host to
// base64 "user:password". No error repeats the content of the file.
func loadCredentials(p string) (map[string]string, error) {
	f, err := openCredentials(p)
	if err != nil {
		return nil, fmt.Errorf("credentials_file: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCredentials+1))
	if err != nil {
		return nil, fmt.Errorf("credentials_file: %w", err)
	}
	if len(b) > maxCredentials {
		return nil, fmt.Errorf("credentials_file: more than %d bytes", maxCredentials)
	}
	var doc struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil, errors.New(`credentials_file: want JSON {"auths":{"host":{"auth":"base64(user:password)"}}}`)
	}
	out := map[string]string{}
	for host, a := range doc.Auths {
		raw, err := base64.StdEncoding.DecodeString(a.Auth)
		if err != nil || !strings.Contains(string(raw), ":") {
			return nil, errors.New("credentials_file: an auth is not base64(user:password)")
		}
		out[host] = a.Auth
	}
	return out, nil
}

// noDowngrade refuses to follow a redirect from https to anything else. It sits
// on the transport because image.RegistryOptions sets the CheckRedirect of the
// client it is given.
type noDowngrade struct{ base http.RoundTripper }

func (t noDowngrade) RoundTrip(req *http.Request) (*http.Response, error) {
	// Response is set on the request that follows a redirect only.
	if from := req.Response; from != nil && from.Request.URL.Scheme == "https" && req.URL.Scheme != "https" {
		return nil, errors.New("redirect from https to plain http: refused")
	}
	return t.base.RoundTrip(req)
}

// basicAuth adds the credentials of a request's own host, over https (or to
// this machine), when the request carries none. A redirect or a token realm on
// another host therefore never receives them.
type basicAuth struct {
	base  http.RoundTripper
	auths map[string]string
}

func (t basicAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	a := t.auths[req.URL.Host]
	if a != "" && req.Header.Get("Authorization") == "" &&
		(req.URL.Scheme == "https" || config.Loopback(req.URL.Host)) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Basic "+a)
	}
	return t.base.RoundTrip(req)
}
