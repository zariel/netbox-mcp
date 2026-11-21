package main

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfig(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		cfg, err := loadConfig(env(map[string]string{
			"NETBOX_URL":     "https://netbox.example/netbox",
			"NETBOX_TOKEN":   "nb",
			"MCP_AUTH_TOKEN": "mcp",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.netboxURL.String(); got != "https://netbox.example/netbox/" {
			t.Errorf("netboxURL = %q, want trailing slash so API paths stay under the base path", got)
		}
		if cfg.listenAddr != ":8000" {
			t.Errorf("listenAddr = %q, want :8000", cfg.listenAddr)
		}
	})

	t.Run("missing", func(t *testing.T) {
		_, err := loadConfig(env(nil))
		if err == nil {
			t.Fatal("want error")
		}
		for _, name := range []string{"NETBOX_URL", "NETBOX_TOKEN", "MCP_AUTH_TOKEN"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error %q does not mention %s", err, name)
			}
		}
	})

	t.Run("invalid url", func(t *testing.T) {
		for _, raw := range []string{"netbox.example", "ftp://netbox.example", "https://"} {
			_, err := loadConfig(env(map[string]string{"NETBOX_URL": raw, "NETBOX_TOKEN": "nb", "MCP_AUTH_TOKEN": "mcp"}))
			if err == nil || !strings.Contains(err.Error(), "NETBOX_URL") {
				t.Errorf("NETBOX_URL=%q: err = %v, want NETBOX_URL error", raw, err)
			}
		}
	})
}
