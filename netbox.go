package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// netbox is a minimal NetBox REST client. Object types are addressed as
// "app_label.model" and resolved to REST endpoints through
// /api/core/object-types/, so plugin models work without a hand-written map.
type netbox struct {
	base       *url.URL
	public     *url.URL
	authHeader string
	http       *http.Client

	mu        sync.Mutex
	endpoints map[string]objectType
}

type objectType struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	endpoint string
}

// newNetbox returns a client for the NetBox API at base. When public is
// non-nil, NetBox builds the url and display_url links in its responses from
// public's scheme and host instead of base's.
func newNetbox(base, public *url.URL, token string, hc *http.Client) *netbox {
	// NetBox v2 tokens ("nbt_<key>.<secret>") use the Bearer scheme; legacy v1
	// tokens use the Token scheme.
	auth := "Token " + token
	if strings.HasPrefix(token, "nbt_") {
		auth = "Bearer " + token
	}
	return &netbox{base: base, public: public, authHeader: auth, http: hc}
}

// apiError carries NetBox's response body verbatim so validation messages
// reach the model unchanged.
type apiError struct {
	method, path string
	status       int
	body         string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("NetBox %s %s returned %d: %s", e.method, e.path, e.status, e.body)
}

// do sends a request and returns the compacted JSON response body, or nil for
// an empty body. path is resolved against the base URL; absolute paths such as
// object-type endpoints already include any NetBox base path.
func (n *netbox) do(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	ref, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	u := n.base.ResolveReference(ref)
	u.RawQuery = query.Encode()

	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", n.authHeader)
	req.Header.Set("Accept", "application/json")
	if n.public != nil {
		// NetBox enables USE_X_FORWARDED_HOST and trusts X-Forwarded-Proto
		// through SECURE_PROXY_SSL_HEADER, so these headers set the scheme and
		// host of every absolute link it returns.
		req.Header.Set("X-Forwarded-Host", n.public.Host)
		req.Header.Set("X-Forwarded-Proto", n.public.Scheme)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := n.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{method: method, path: u.Path, status: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}

	var out bytes.Buffer
	if err := json.Compact(&out, raw); err != nil {
		return nil, fmt.Errorf("NetBox %s %s returned non-JSON response: %w", method, u.Path, err)
	}
	return out.Bytes(), nil
}

type page struct {
	Count   int             `json:"count"`
	Results json.RawMessage `json:"results"`
}

// list fetches one page and drops NetBox's next/previous links, which the
// caller reproduces with limit and offset.
func (n *netbox) list(ctx context.Context, path string, query url.Values) (page, error) {
	raw, err := n.do(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return page{}, err
	}
	var p page
	if err := json.Unmarshal(raw, &p); err != nil {
		return page{}, fmt.Errorf("decoding NetBox list response: %w", err)
	}
	return p, nil
}

// objectTypes returns every object type that has a REST endpoint, sorted by
// type. The result is cached; refresh forces a reload, which picks up models
// from newly installed plugins.
func (n *netbox) objectTypes(ctx context.Context, refresh bool) ([]objectType, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.endpoints == nil || refresh {
		endpoints := map[string]objectType{}
		for offset := 0; ; {
			q := url.Values{"limit": {"1000"}, "offset": {strconv.Itoa(offset)}}
			raw, err := n.do(ctx, http.MethodGet, "api/core/object-types/", q, nil)
			if err != nil {
				return nil, err
			}
			var p struct {
				Count   int `json:"count"`
				Results []struct {
					AppLabel string  `json:"app_label"`
					Model    string  `json:"model"`
					Display  string  `json:"display"`
					Endpoint *string `json:"rest_api_endpoint"`
				} `json:"results"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, fmt.Errorf("decoding object types: %w", err)
			}
			for _, r := range p.Results {
				if r.Endpoint == nil || *r.Endpoint == "" {
					continue
				}
				t := r.AppLabel + "." + r.Model
				endpoints[t] = objectType{Type: t, Name: r.Display, endpoint: *r.Endpoint}
			}
			offset += len(p.Results)
			if len(p.Results) == 0 || offset >= p.Count {
				break
			}
		}
		n.endpoints = endpoints
	}

	types := make([]objectType, 0, len(n.endpoints))
	for _, t := range n.endpoints {
		types = append(types, t)
	}
	sort.Slice(types, func(i, j int) bool { return types[i].Type < types[j].Type })
	return types, nil
}

// endpoint returns the REST list endpoint for an object type, reloading the
// object types once if the type is unknown.
func (n *netbox) endpoint(ctx context.Context, objectType string) (string, error) {
	for _, refresh := range []bool{false, true} {
		types, err := n.objectTypes(ctx, refresh)
		if err != nil {
			return "", err
		}
		for _, t := range types {
			if t.Type == objectType {
				return t.endpoint, nil
			}
		}
	}
	return "", fmt.Errorf("unknown object type %q; use list_object_types to find valid app_label.model names", objectType)
}

func detailPath(endpoint string, id int) string {
	return endpoint + strconv.Itoa(id) + "/"
}
