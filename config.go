package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

type config struct {
	netboxURL   *url.URL
	netboxToken string
	authToken   string
	listenAddr  string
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
	} else if u, err := url.Parse(raw); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, fmt.Errorf("NETBOX_URL must be an absolute http or https URL, got %q", raw))
	} else {
		// A trailing slash makes relative API paths resolve beneath any base path.
		if !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
		cfg.netboxURL = u
	}
	if cfg.netboxToken == "" {
		errs = append(errs, errors.New("NETBOX_TOKEN is required"))
	}
	if cfg.authToken == "" {
		errs = append(errs, errors.New("MCP_AUTH_TOKEN is required"))
	}

	return cfg, errors.Join(errs...)
}
