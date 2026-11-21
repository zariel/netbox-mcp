package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestForwardedHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, public, wantHost, wantProto string
	}{
		{name: "public url", public: "https://netbox.example:8443", wantHost: "netbox.example:8443", wantProto: "https"},
		{name: "unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got http.Header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)

			base, _ := url.Parse(srv.URL + "/")
			var public *url.URL
			if tc.public != "" {
				public, _ = url.Parse(tc.public)
			}
			n := newNetbox(base, public, "token", srv.Client())
			if _, err := n.do(context.Background(), http.MethodGet, "api/status/", nil, nil); err != nil {
				t.Fatal(err)
			}

			if h := got.Get("X-Forwarded-Host"); h != tc.wantHost {
				t.Errorf("X-Forwarded-Host = %q, want %q", h, tc.wantHost)
			}
			if p := got.Get("X-Forwarded-Proto"); p != tc.wantProto {
				t.Errorf("X-Forwarded-Proto = %q, want %q", p, tc.wantProto)
			}
		})
	}
}
