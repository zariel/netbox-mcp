package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

type config struct {
	netboxURL *url.URL
	// netboxPublicURL is where users reach NetBox, or nil when links in
	// NetBox responses should keep netboxURL's scheme and host.
	netboxPublicURL *url.URL
	netboxToken     string
	authToken       string
	listenAddr      string
}

// loadConfig reads configuration from getenv and reports every problem at once
// so a misconfigured deployment fails on its first start.
func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{
		netboxToken: getenv("NETBOX_TOKEN"),
		authToken:   getenv("MCP_AUTH_TOKEN"),
		listenAddr:  getenv("LISTEN_ADDR"),
	}
	if cfg.listenAddr == "" {
		cfg.listenAddr = ":8000"
	}

	var errs []error
	if raw := getenv("NETBOX_URL"); raw == "" {
		errs = append(errs, errors.New("NETBOX_URL is required"))
	} else if u, err := parseHTTPURL("NETBOX_URL", raw); err != nil {
		errs = append(errs, err)
	} else {
		// A trailing slash makes relative API paths resolve beneath any base path.
		if !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
		cfg.netboxURL = u
	}
	if raw := getenv("NETBOX_PUBLIC_URL"); raw != "" {
		if u, err := parseHTTPURL("NETBOX_PUBLIC_URL", raw); err != nil {
			errs = append(errs, err)
		} else {
			cfg.netboxPublicURL = u
		}
	}
	if cfg.netboxToken == "" {
		errs = append(errs, errors.New("NETBOX_TOKEN is required"))
	}
	if cfg.authToken == "" {
		errs = append(errs, errors.New("MCP_AUTH_TOKEN is required"))
	}

	return cfg, errors.Join(errs...)
}

func parseHTTPURL(name, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s must be an absolute http or https URL, got %q", name, raw)
	}
	return u, nil
}
