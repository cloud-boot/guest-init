package datasource

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultMetadataURL is the link-local metadata service address.
const DefaultMetadataURL = "http://169.254.169.254"

// MetadataService reads the tree over HTTP from <BaseURL>/openstack/.
type MetadataService struct {
	BaseURL string        // default DefaultMetadataURL
	Timeout time.Duration // per request, default 5s
	Retries int           // extra attempts after the first, default 5
	Backoff time.Duration // base delay, grows linearly; default 1s
	Client  *http.Client  // optional

	sleep func(context.Context, time.Duration) error
}

// Name implements Source.
func (m *MetadataService) Name() string { return "metadata-service" }

// Fetch implements Source.
func (m *MetadataService) Fetch(ctx context.Context) (*Data, error) {
	base, err := m.base()
	if err != nil {
		return nil, err
	}
	return load(ctx, m.Name(), &httpTransport{m: m, base: base})
}

func (m *MetadataService) base() (string, error) {
	b := m.BaseURL
	if b == "" {
		b = DefaultMetadataURL
	}
	u, err := url.Parse(b)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("metadata-service: bad base URL %q", b)
	}
	return strings.TrimRight(b, "/"), nil
}

type httpTransport struct {
	m    *MetadataService
	base string
}

func (t *httpTransport) client() *http.Client {
	if t.m.Client != nil {
		return t.m.Client
	}
	to := t.m.Timeout
	if to == 0 {
		to = 5 * time.Second
	}
	return &http.Client{
		Timeout: to,
		// A metadata service never redirects; following one would let a
		// hostile network steer the guest elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (t *httpTransport) Versions(ctx context.Context) ([]string, error) {
	b, err := t.get(ctx, t.base+"/openstack", MaxMetaData)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(b)), nil
}

func (t *httpTransport) Get(ctx context.Context, version, file string, max int64) ([]byte, error) {
	return t.get(ctx, t.base+"/openstack/"+version+"/"+file, max)
}

type statusError int

func (s statusError) Error() string { return fmt.Sprintf("HTTP status %d", int(s)) }

// get retries transient failures (network errors, 5xx); 404 is ErrNotFound and
// any other status is final.
func (t *httpTransport) get(ctx context.Context, u string, max int64) ([]byte, error) {
	retries := t.m.Retries
	if retries == 0 {
		retries = 5
	}
	backoff := t.m.Backoff
	if backoff == 0 {
		backoff = time.Second
	}
	sleep := t.m.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	var last error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			if err := sleep(ctx, time.Duration(attempt)*backoff); err != nil {
				return nil, err
			}
		}
		b, err := t.once(ctx, u, max)
		if err == nil {
			return b, nil
		}
		last = err
		var se statusError
		if errors.Is(err, ErrNotFound) || ctx.Err() != nil || (errors.As(err, &se) && int(se) < 500) || errors.Is(err, errTooLarge) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("GET %s: after %d attempts: %w", u, retries+1, last)
}

var errTooLarge = errors.New("response exceeds the size cap")

func (t *httpTransport) once(ctx context.Context, u string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, statusError(resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("GET %s: %w (cap %d)", u, errTooLarge, max)
	}
	return b, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
