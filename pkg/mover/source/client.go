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

package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// Client talks to a single Distribution registry on behalf of the engine.
//
// It is a thin wrapper over go-containerregistry's `remote` package. Auth is
// supplied as an authn.Authenticator so the operator (Kubernetes-Secret-backed
// basic/bearer credential) and the self-service service (per-user registry
// token from Distribution's token-service flow) can both use the same client.
type Client struct {
	registry  name.Registry
	auth      authn.Authenticator
	transport http.RoundTripper // optional override, primarily for tests
}

// Option configures a Client.
type Option func(*Client)

// WithTransport overrides the HTTP transport used for registry calls. Tests use
// this to point at an httptest server; production callers should leave it unset.
func WithTransport(rt http.RoundTripper) Option {
	return func(c *Client) { c.transport = rt }
}

// NewClient builds a Client targeting the given registry URL.
//
// The URL may be in any of these forms:
//   - "https://registry.internal.example.com"
//   - "http://localhost:5000"
//   - "registry.internal.example.com" (defaults to https)
//
// http:// URLs are treated as insecure registries. The Authenticator must be
// non-nil; callers that don't need auth can pass authn.Anonymous.
func NewClient(registryURL string, auth authn.Authenticator, opts ...Option) (*Client, error) {
	if auth == nil {
		return nil, errors.New("source: authenticator must not be nil (use authn.Anonymous if no auth is needed)")
	}

	host, insecure, err := parseRegistryURL(registryURL)
	if err != nil {
		return nil, err
	}

	var regOpts []name.Option
	if insecure {
		regOpts = append(regOpts, name.Insecure)
	}
	reg, err := name.NewRegistry(host, regOpts...)
	if err != nil {
		return nil, fmt.Errorf("source: parse registry %q: %w", registryURL, err)
	}

	c := &Client{registry: reg, auth: auth}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Registry returns the parsed registry identity (host[:port], scheme).
func (c *Client) Registry() name.Registry { return c.registry }

// Catalog returns every repository the source registry exposes for this client's
// credentials. go-containerregistry handles pagination (`?n=`/`?last=`) internally.
func (c *Client) Catalog(ctx context.Context) ([]string, error) {
	repos, err := remote.Catalog(ctx, c.registry, c.remoteOpts(ctx)...)
	if err != nil {
		return nil, classify("catalog", err)
	}
	return repos, nil
}

// Tags lists every tag in a repository, paginated under the hood.
func (c *Client) Tags(ctx context.Context, repository string) ([]string, error) {
	repo, err := name.NewRepository(c.registry.Name()+"/"+repository, c.nameOpts()...)
	if err != nil {
		return nil, fmt.Errorf("source: parse repository %q: %w", repository, err)
	}
	tags, err := remote.List(repo, c.remoteOpts(ctx)...)
	if err != nil {
		return nil, classify(fmt.Sprintf("list tags %q", repository), err)
	}
	return tags, nil
}

// Descriptor is a small, value-type subset of v1.Descriptor that is sufficient
// for filtering and planning. We keep it private to the engine so callers
// don't accidentally take a hard dependency on go-containerregistry types.
type Descriptor struct {
	Digest    string // e.g. "sha256:abc..."
	MediaType string
	Size      int64
}

// HeadManifest returns the manifest descriptor for (repository, reference)
// without fetching the manifest body. Used during planning to capture each
// surviving (repo, tag) pair's digest cheaply. `reference` may be a tag or digest.
func (c *Client) HeadManifest(ctx context.Context, repository, reference string) (*Descriptor, error) {
	ref, err := c.parseRef(repository, reference)
	if err != nil {
		return nil, err
	}
	desc, err := remote.Head(ref, c.remoteOpts(ctx)...)
	if err != nil {
		return nil, classify(fmt.Sprintf("head %s", ref), err)
	}
	return &Descriptor{
		Digest:    desc.Digest.String(),
		MediaType: string(desc.MediaType),
		Size:      desc.Size,
	}, nil
}

// GetImage returns the image's v1.Image so callers can inspect manifest, config,
// and layers (the copy package needs this; filters that read manifest config
// `created` need it too).
func (c *Client) GetImage(ctx context.Context, repository, reference string) (v1.Image, error) {
	ref, err := c.parseRef(repository, reference)
	if err != nil {
		return nil, err
	}
	img, err := remote.Image(ref, c.remoteOpts(ctx)...)
	if err != nil {
		return nil, classify(fmt.Sprintf("get image %s", ref), err)
	}
	return img, nil
}

func (c *Client) parseRef(repository, reference string) (name.Reference, error) {
	full := c.registry.Name() + "/" + repository + ":" + reference
	if strings.HasPrefix(reference, "sha256:") {
		full = c.registry.Name() + "/" + repository + "@" + reference
	}
	ref, err := name.ParseReference(full, c.nameOpts()...)
	if err != nil {
		return nil, fmt.Errorf("source: parse reference %q: %w", full, err)
	}
	return ref, nil
}

func (c *Client) nameOpts() []name.Option {
	var opts []name.Option
	if c.registry.Scheme() == "http" {
		opts = append(opts, name.Insecure)
	}
	return opts
}

func (c *Client) remoteOpts(ctx context.Context) []remote.Option {
	opts := []remote.Option{
		remote.WithAuth(c.auth),
		remote.WithContext(ctx),
	}
	if c.transport != nil {
		opts = append(opts, remote.WithTransport(c.transport))
	}
	return opts
}

// parseRegistryURL accepts "https://host[:port]", "http://host[:port]", or a
// bare "host[:port]" and returns (host[:port], insecure).
func parseRegistryURL(raw string) (string, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, errors.New("source: registry URL is empty")
	}
	if !strings.Contains(raw, "://") {
		return raw, false, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, fmt.Errorf("source: parse registry URL %q: %w", raw, err)
	}
	switch u.Scheme {
	case "https":
		return u.Host, false, nil
	case "http":
		return u.Host, true, nil
	default:
		return "", false, fmt.Errorf("source: unsupported scheme %q (want http or https)", u.Scheme)
	}
}

// classify wraps go-containerregistry transport errors into the engine's
// error categories so callers (filters, retry logic, the controller) can
// reason about failures without importing remote/transport.
func classify(op string, err error) error {
	if err == nil {
		return nil
	}
	var te *transport.Error
	if errors.As(err, &te) {
		switch te.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return &AuthError{Op: op, Status: te.StatusCode, Err: err}
		case http.StatusNotFound:
			return &NotFoundError{Op: op, Err: err}
		case http.StatusTooManyRequests:
			return &ThrottleError{Op: op, RetryAfter: retryAfter(te), Err: err}
		}
		if te.StatusCode >= 500 {
			return &ServerError{Op: op, Status: te.StatusCode, Err: err}
		}
	}
	return fmt.Errorf("source %s: %w", op, err)
}

func retryAfter(te *transport.Error) time.Duration {
	// transport.Error doesn't surface Retry-After directly; the engine's retry
	// loop applies its own backoff. Return zero so callers fall back to that.
	_ = te
	return 0
}

// Error types the engine inspects via errors.As.

// AuthError indicates a 401/403 from the registry.
type AuthError struct {
	Op     string
	Status int
	Err    error
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("source %s: auth %d: %v", e.Op, e.Status, e.Err)
}
func (e *AuthError) Unwrap() error { return e.Err }

// NotFoundError indicates a 404. For HeadManifest this means the tag/digest is gone;
// for Tags it means the repo is gone.
type NotFoundError struct {
	Op  string
	Err error
}

func (e *NotFoundError) Error() string { return fmt.Sprintf("source %s: not found: %v", e.Op, e.Err) }
func (e *NotFoundError) Unwrap() error { return e.Err }

// ThrottleError indicates the registry rate-limited us (429).
type ThrottleError struct {
	Op         string
	RetryAfter time.Duration
	Err        error
}

func (e *ThrottleError) Error() string {
	return fmt.Sprintf("source %s: throttled (retry after %s): %v", e.Op, e.RetryAfter, e.Err)
}
func (e *ThrottleError) Unwrap() error { return e.Err }

// ServerError indicates a 5xx from the registry.
type ServerError struct {
	Op     string
	Status int
	Err    error
}

func (e *ServerError) Error() string {
	return fmt.Sprintf("source %s: server %d: %v", e.Op, e.Status, e.Err)
}
func (e *ServerError) Unwrap() error { return e.Err }
