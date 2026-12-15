package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type recorded struct {
	method, path, auth string
	query              url.Values
	body               any // decoded JSON, nil when the request had no body
}

type reply struct {
	status int
	body   string
}

// fakeNetbox serves NetBox under the /nb/ base path, so endpoint resolution
// that drops or duplicates the base path fails. It answers object-type
// queries itself and records every other request.
type fakeNetbox struct {
	t *testing.T

	mu      sync.Mutex
	types   []map[string]any
	replies map[string]reply
	reqs    []recorded
}

func (f *fakeNetbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/nb/api/core/object-types/" {
		json.NewEncoder(w).Encode(map[string]any{"count": len(f.types), "next": nil, "previous": nil, "results": f.types})
		return
	}

	rec := recorded{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), query: r.URL.Query()}
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		if err := json.Unmarshal(raw, &rec.body); err != nil {
			f.t.Errorf("request body is not JSON: %q", raw)
		}
	}
	f.reqs = append(f.reqs, rec)

	rep, ok := f.replies[r.Method+" "+r.URL.Path]
	if !ok {
		rep = reply{http.StatusNotFound, `{"detail":"Not found."}`}
	}
	w.WriteHeader(rep.status)
	io.WriteString(w, rep.body)
}

func (f *fakeNetbox) reply(method, path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[method+" "+path] = reply{status, body}
}

func (f *fakeNetbox) addType(appLabel, model string, endpoint any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.types = append(f.types, map[string]any{
		"app_label":         appLabel,
		"model":             model,
		"display":           appLabel + " > " + model,
		"rest_api_endpoint": endpoint,
	})
}

func (f *fakeNetbox) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

// only returns the single recorded request, failing if there was not exactly one.
func (f *fakeNetbox) only(t *testing.T) recorded {
	t.Helper()
	reqs := f.requests()
	if len(reqs) != 1 {
		t.Fatalf("got %d NetBox requests, want 1: %+v", len(reqs), reqs)
	}
	return reqs[0]
}

type harness struct {
	nb      *fakeNetbox
	session *mcp.ClientSession
}

func newHarness(t *testing.T, token string) *harness {
	t.Helper()
	f := &fakeNetbox{t: t, replies: map[string]reply{}}
	f.addType("ipam", "prefix", "/nb/api/ipam/prefixes/")
	f.addType("ipam", "iprange", "/nb/api/ipam/ip-ranges/")
	f.addType("ipam", "vlangroup", "/nb/api/ipam/vlan-groups/")
	f.addType("dcim", "device", "/nb/api/dcim/devices/")
	f.addType("users", "token", nil)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	base, _ := url.Parse(srv.URL + "/nb/")
	server := newServer(newNetbox(base, nil, token, srv.Client()), "test", false)

	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })

	return &harness{nb: f, session: cs}
}

// call invokes a tool and returns its text output and whether it was a tool error.
func (h *harness) call(t *testing.T, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

// ok invokes a tool that must succeed and returns its decoded JSON output.
func (h *harness) ok(t *testing.T, name string, args map[string]any) any {
	t.Helper()
	text, isErr := h.call(t, name, args)
	if isErr {
		t.Fatalf("%s: tool error: %s", name, text)
	}
	return decode(t, text)
}

func decode(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("invalid JSON %q: %v", s, err)
	}
	return v
}

func assertEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %#v\n want %#v", what, got, want)
	}
}

func TestAuthorizationHeader(t *testing.T) {
	for _, tc := range []struct{ name, token, want string }{
		{"v1", "0123456789abcdef", "Token 0123456789abcdef"},
		{"v2", "nbt_abc.def", "Bearer nbt_abc.def"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.token)
			h.nb.reply("GET", "/nb/api/ipam/prefixes/1/", 200, `{"id":1}`)

			h.ok(t, "get_object", map[string]any{"object_type": "ipam.prefix", "id": 1})

			assertEqual(t, "Authorization", h.nb.only(t).auth, tc.want)
		})
	}
}

func TestGetObjects(t *testing.T) {
	h := newHarness(t, "tok")
	h.nb.reply("GET", "/nb/api/ipam/prefixes/", 200,
		`{"count": 120, "next": "http://x/?offset=30", "previous": "http://x/?offset=10", "results": [{"id": 1}, {"id": 2}]}`)

	got := h.ok(t, "get_objects", map[string]any{
		"object_type": "ipam.prefix",
		"filters": map[string]any{
			"status":      []any{"active", "planned"},
			"vrf_id":      nil,
			"mask_length": 24,
			"is_pool":     false,
		},
		"fields":   []any{"id", "prefix"},
		"brief":    true,
		"limit":    10,
		"offset":   20,
		"ordering": "-prefix,id",
	})

	req := h.nb.only(t)
	assertEqual(t, "method", req.method, "GET")
	assertEqual(t, "query", req.query, url.Values{
		"status":      {"active", "planned"},
		"vrf_id":      {"null"},
		"mask_length": {"24"},
		"is_pool":     {"false"},
		"fields":      {"id,prefix"},
		"brief":       {"true"},
		"limit":       {"10"},
		"offset":      {"20"},
		"ordering":    {"-prefix,id"},
	})
	assertEqual(t, "result", got, decode(t, `{"count": 120, "results": [{"id": 1}, {"id": 2}]}`))
}

func TestGetObjectsRejectsObjectFilter(t *testing.T) {
	h := newHarness(t, "tok")

	_, isErr := h.call(t, "get_objects", map[string]any{
		"object_type": "ipam.prefix",
		"filters":     map[string]any{"site": map[string]any{"slug": "home"}},
	})

	if !isErr {
		t.Error("want tool error for an object-valued filter")
	}
	assertEqual(t, "requests", len(h.nb.requests()), 0)
}

func TestGetObject(t *testing.T) {
	h := newHarness(t, "tok")
	h.nb.reply("GET", "/nb/api/dcim/devices/7/", 200, `{"id": 7, "name": "gw"}`)

	got := h.ok(t, "get_object", map[string]any{"object_type": "dcim.device", "id": 7, "fields": []any{"id", "name"}})

	req := h.nb.only(t)
	assertEqual(t, "path", req.path, "/nb/api/dcim/devices/7/")
	assertEqual(t, "query", req.query, url.Values{"fields": {"id,name"}})
	assertEqual(t, "result", got, decode(t, `{"id": 7, "name": "gw"}`))
}

func TestUnknownObjectType(t *testing.T) {
	h := newHarness(t, "tok")

	text, isErr := h.call(t, "get_objects", map[string]any{"object_type": "users.token"})

	if !isErr || !strings.Contains(text, "unknown object type") {
		t.Errorf("type without REST endpoint: got %q (error=%v), want unknown object type error", text, isErr)
	}
	assertEqual(t, "requests", len(h.nb.requests()), 0)
}

func TestObjectTypes(t *testing.T) {
	h := newHarness(t, "tok")

	got := h.ok(t, "list_object_types", nil)

	assertEqual(t, "types", got, decode(t, `[
		{"type": "dcim.device", "name": "dcim > device"},
		{"type": "ipam.iprange", "name": "ipam > iprange"},
		{"type": "ipam.prefix", "name": "ipam > prefix"},
		{"type": "ipam.vlangroup", "name": "ipam > vlangroup"}
	]`))

	t.Run("new type after caching", func(t *testing.T) {
		h.nb.addType("netbox_dns", "zone", "/nb/api/plugins/netbox-dns/zones/")
		h.nb.reply("GET", "/nb/api/plugins/netbox-dns/zones/", 200, `{"count": 0, "results": []}`)

		h.ok(t, "get_objects", map[string]any{"object_type": "netbox_dns.zone"})
	})
}

func TestSearchObjects(t *testing.T) {
	h := newHarness(t, "tok")
	h.nb.reply("GET", "/nb/api/dcim/devices/", 200, `{"count": 1, "next": null, "previous": null, "results": [{"id": 3, "display": "gw01"}]}`)
	h.nb.reply("GET", "/nb/api/ipam/prefixes/", 200, `{"count": 0, "next": null, "previous": null, "results": []}`)
	h.nb.reply("GET", "/nb/api/ipam/ip-ranges/", 403, `{"detail":"You do not have permission to perform this action."}`)

	got := h.ok(t, "search_objects", map[string]any{
		"query":        "gw",
		"object_types": []any{"dcim.device", "ipam.prefix", "ipam.iprange"},
	})

	reqs := h.nb.requests()
	assertEqual(t, "requests", len(reqs), 3)
	for _, req := range reqs {
		assertEqual(t, req.path+" query", req.query, url.Values{"q": {"gw"}, "limit": {"5"}, "brief": {"true"}})
	}
	results := got.(map[string]any)
	assertEqual(t, "matches", results["matches"], decode(t, `{"dcim.device": {"count": 1, "results": [{"id": 3, "display": "gw01"}]}}`))
	errs, _ := results["errors"].(map[string]any)
	if msg, _ := errs["ipam.iprange"].(string); !strings.Contains(msg, "You do not have permission") {
		t.Errorf("errors = %v, want NetBox's ipam.iprange denial", results["errors"])
	}

	t.Run("fields replace brief", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("GET", "/nb/api/dcim/devices/", 200, `{"count": 0, "results": []}`)

		h.ok(t, "search_objects", map[string]any{"query": "gw", "object_types": []any{"dcim.device"}, "fields": []any{"id"}, "limit": 2})

		assertEqual(t, "query", h.nb.only(t).query, url.Values{"q": {"gw"}, "limit": {"2"}, "fields": {"id"}})
	})
}

func TestGetChangelogs(t *testing.T) {
	h := newHarness(t, "tok")
	h.nb.reply("GET", "/nb/api/core/object-changes/", 200, `{"count": 1, "next": null, "previous": null, "results": [{"id": 9}]}`)

	got := h.ok(t, "get_changelogs", map[string]any{
		"filters": map[string]any{"changed_object_type": "ipam.prefix", "changed_object_id": 42},
		"limit":   5,
	})

	req := h.nb.only(t)
	assertEqual(t, "method", req.method, "GET")
	assertEqual(t, "path", req.path, "/nb/api/core/object-changes/")
	assertEqual(t, "query", req.query, url.Values{"changed_object_type": {"ipam.prefix"}, "changed_object_id": {"42"}, "limit": {"5"}})
	assertEqual(t, "result", got, decode(t, `{"count": 1, "results": [{"id": 9}]}`))
}

func TestCreateObjects(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("POST", "/nb/api/ipam/prefixes/", 201, `{"id": 5, "prefix": "10.9.0.0/24"}`)

		got := h.ok(t, "create_objects", map[string]any{
			"object_type": "ipam.prefix",
			"objects":     []any{map[string]any{"prefix": "10.9.0.0/24", "status": "active"}},
		})

		req := h.nb.only(t)
		assertEqual(t, "method", req.method, "POST")
		assertEqual(t, "path", req.path, "/nb/api/ipam/prefixes/")
		assertEqual(t, "body", req.body, decode(t, `{"prefix": "10.9.0.0/24", "status": "active"}`))
		assertEqual(t, "result", got, decode(t, `{"id": 5, "prefix": "10.9.0.0/24"}`))
	})

	t.Run("bulk", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("POST", "/nb/api/ipam/prefixes/", 201, `[{"id": 5}, {"id": 6}]`)

		h.ok(t, "create_objects", map[string]any{
			"object_type": "ipam.prefix",
			"objects":     []any{map[string]any{"prefix": "10.9.0.0/24"}, map[string]any{"prefix": "10.9.1.0/24"}},
		})

		assertEqual(t, "body", h.nb.only(t).body, decode(t, `[{"prefix": "10.9.0.0/24"}, {"prefix": "10.9.1.0/24"}]`))
	})

	t.Run("validation error", func(t *testing.T) {
		h := newHarness(t, "tok")
		const netboxErr = `{"prefix":["This field is required."]}`
		h.nb.reply("POST", "/nb/api/ipam/prefixes/", 400, netboxErr)

		text, isErr := h.call(t, "create_objects", map[string]any{
			"object_type": "ipam.prefix",
			"objects":     []any{map[string]any{"status": "active"}},
		})

		if !isErr || !strings.Contains(text, netboxErr) || !strings.Contains(text, "400") {
			t.Errorf("got %q (error=%v), want tool error containing status and %s", text, isErr, netboxErr)
		}
	})
}

func TestUpdateObjects(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("PATCH", "/nb/api/ipam/prefixes/42/", 200, `{"id": 42, "description": "lab"}`)

		got := h.ok(t, "update_objects", map[string]any{
			"object_type": "ipam.prefix",
			"objects":     []any{map[string]any{"id": 42, "description": "lab"}},
		})

		req := h.nb.only(t)
		assertEqual(t, "method", req.method, "PATCH")
		assertEqual(t, "path", req.path, "/nb/api/ipam/prefixes/42/")
		assertEqual(t, "body", req.body, decode(t, `{"id": 42, "description": "lab"}`))
		assertEqual(t, "result", got, decode(t, `{"id": 42, "description": "lab"}`))
	})

	t.Run("bulk", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("PATCH", "/nb/api/ipam/prefixes/", 200, `[{"id": 1}, {"id": 2}]`)

		h.ok(t, "update_objects", map[string]any{
			"object_type": "ipam.prefix",
			"objects":     []any{map[string]any{"id": 1, "status": "reserved"}, map[string]any{"id": 2, "status": "reserved"}},
		})

		req := h.nb.only(t)
		assertEqual(t, "method", req.method, "PATCH")
		assertEqual(t, "path", req.path, "/nb/api/ipam/prefixes/")
		assertEqual(t, "body", req.body, decode(t, `[{"id": 1, "status": "reserved"}, {"id": 2, "status": "reserved"}]`))
	})

	t.Run("missing id", func(t *testing.T) {
		h := newHarness(t, "tok")

		_, isErr := h.call(t, "update_objects", map[string]any{
			"object_type": "ipam.prefix",
			"objects":     []any{map[string]any{"id": 1, "status": "reserved"}, map[string]any{"status": "reserved"}},
		})

		if !isErr {
			t.Error("want tool error when an object has no id")
		}
		assertEqual(t, "requests", len(h.nb.requests()), 0)
	})
}

func TestDeleteObjects(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("DELETE", "/nb/api/ipam/prefixes/42/", 204, "")

		got := h.ok(t, "delete_objects", map[string]any{"object_type": "ipam.prefix", "ids": []any{42}})

		req := h.nb.only(t)
		assertEqual(t, "method", req.method, "DELETE")
		assertEqual(t, "path", req.path, "/nb/api/ipam/prefixes/42/")
		assertEqual(t, "body", req.body, nil)
		assertEqual(t, "result", got, decode(t, `{"deleted": [42]}`))
	})

	t.Run("bulk", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("DELETE", "/nb/api/ipam/prefixes/", 204, "")

		h.ok(t, "delete_objects", map[string]any{"object_type": "ipam.prefix", "ids": []any{1, 2}})

		req := h.nb.only(t)
		assertEqual(t, "path", req.path, "/nb/api/ipam/prefixes/")
		assertEqual(t, "body", req.body, decode(t, `[{"id": 1}, {"id": 2}]`))
	})

	t.Run("not found", func(t *testing.T) {
		h := newHarness(t, "tok")

		_, isErr := h.call(t, "delete_objects", map[string]any{"object_type": "ipam.prefix", "ids": []any{99}})

		if !isErr {
			t.Error("want tool error when NetBox returns 404")
		}
	})
}

func TestListAvailable(t *testing.T) {
	for _, tc := range []struct {
		kind, parentType, path string
	}{
		{"prefixes", "ipam.prefix", "/nb/api/ipam/prefixes/42/available-prefixes/"},
		{"ips", "ipam.prefix", "/nb/api/ipam/prefixes/42/available-ips/"},
		{"ips", "ipam.iprange", "/nb/api/ipam/ip-ranges/42/available-ips/"},
		{"vlans", "ipam.vlangroup", "/nb/api/ipam/vlan-groups/42/available-vlans/"},
	} {
		t.Run(tc.kind+" in "+tc.parentType, func(t *testing.T) {
			h := newHarness(t, "tok")
			h.nb.reply("GET", tc.path, 200, `[{"family": 4, "address": "10.0.11.2/24", "vrf": null}]`)

			got := h.ok(t, "list_available", map[string]any{"kind": tc.kind, "parent_type": tc.parentType, "parent_id": 42, "limit": 3})

			req := h.nb.only(t)
			assertEqual(t, "method", req.method, "GET")
			assertEqual(t, "path", req.path, tc.path)
			assertEqual(t, "query", req.query, url.Values{"limit": {"3"}})
			assertEqual(t, "result", got, decode(t, `[{"family": 4, "address": "10.0.11.2/24", "vrf": null}]`))
		})
	}

	t.Run("limit enforced", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("GET", "/nb/api/ipam/prefixes/42/available-prefixes/", 200, `[{"prefix": "10.0.0.0/21"}, {"prefix": "10.0.8.0/23"}, {"prefix": "10.0.10.0/24"}]`)

		got := h.ok(t, "list_available", map[string]any{"kind": "prefixes", "parent_type": "ipam.prefix", "parent_id": 42, "limit": 2})

		assertEqual(t, "result", got, decode(t, `[{"prefix": "10.0.0.0/21"}, {"prefix": "10.0.8.0/23"}]`))
	})

	t.Run("unsupported parent", func(t *testing.T) {
		h := newHarness(t, "tok")

		_, isErr := h.call(t, "list_available", map[string]any{"kind": "vlans", "parent_type": "ipam.prefix", "parent_id": 42})

		if !isErr {
			t.Error("want tool error for VLANs under a prefix")
		}
		assertEqual(t, "requests", len(h.nb.requests()), 0)
	})
}

func TestAllocateAvailable(t *testing.T) {
	t.Run("single", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("POST", "/nb/api/ipam/ip-ranges/3/available-ips/", 201, `{"id": 77, "address": "10.0.11.2/24"}`)

		got := h.ok(t, "allocate_available", map[string]any{
			"kind": "ips", "parent_type": "ipam.iprange", "parent_id": 3,
			"objects": []any{map[string]any{}},
		})

		req := h.nb.only(t)
		assertEqual(t, "method", req.method, "POST")
		assertEqual(t, "path", req.path, "/nb/api/ipam/ip-ranges/3/available-ips/")
		assertEqual(t, "body", req.body, map[string]any{})
		assertEqual(t, "result", got, decode(t, `{"id": 77, "address": "10.0.11.2/24"}`))
	})

	t.Run("bulk", func(t *testing.T) {
		h := newHarness(t, "tok")
		h.nb.reply("POST", "/nb/api/ipam/prefixes/42/available-prefixes/", 201, `[{"id": 1}, {"id": 2}]`)

		h.ok(t, "allocate_available", map[string]any{
			"kind": "prefixes", "parent_type": "ipam.prefix", "parent_id": 42,
			"objects": []any{map[string]any{"prefix_length": 24}, map[string]any{"prefix_length": 26}},
		})

		assertEqual(t, "body", h.nb.only(t).body, decode(t, `[{"prefix_length": 24}, {"prefix_length": 26}]`))
	})

	t.Run("exhausted", func(t *testing.T) {
		h := newHarness(t, "tok")
		const netboxErr = `{"detail":"Insufficient space is available to accommodate the requested prefix size(s)"}`
		h.nb.reply("POST", "/nb/api/ipam/prefixes/42/available-prefixes/", 409, netboxErr)

		text, isErr := h.call(t, "allocate_available", map[string]any{
			"kind": "prefixes", "parent_type": "ipam.prefix", "parent_id": 42,
			"objects": []any{map[string]any{"prefix_length": 8}},
		})

		if !isErr || !strings.Contains(text, netboxErr) {
			t.Errorf("got %q (error=%v), want tool error containing %s", text, isErr, netboxErr)
		}
	})
}

func TestToolAnnotations(t *testing.T) {
	h := newHarness(t, "tok")
	res, err := h.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	readOnly := map[string]bool{}
	destructive := map[string]bool{}
	for _, tool := range res.Tools {
		readOnly[tool.Name] = tool.Annotations.ReadOnlyHint
		destructive[tool.Name] = tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint
	}

	for _, name := range []string{"list_object_types", "get_objects", "get_object", "search_objects", "get_changelogs", "list_available"} {
		if !readOnly[name] {
			t.Errorf("%s: want readOnlyHint", name)
		}
	}
	for _, name := range []string{"create_objects", "update_objects", "delete_objects", "allocate_available"} {
		if readOnly[name] {
			t.Errorf("%s: write tool marked read-only", name)
		}
	}
	for _, name := range []string{"update_objects", "delete_objects"} {
		if !destructive[name] {
			t.Errorf("%s: want destructiveHint", name)
		}
	}
	assertEqual(t, "tool count", len(res.Tools), 10)
}
