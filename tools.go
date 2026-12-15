package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var defaultSearchTypes = []string{
	"dcim.device",
	"dcim.site",
	"dcim.rack",
	"dcim.interface",
	"ipam.ipaddress",
	"ipam.prefix",
	"ipam.vlan",
	"ipam.vrf",
	"virtualization.virtualmachine",
	"circuits.circuit",
	"tenancy.tenant",
}

// availableParents maps each available-* resource to the object types that
// expose it.
var availableParents = map[string][]string{
	"prefixes": {"ipam.prefix"},
	"ips":      {"ipam.prefix", "ipam.iprange"},
	"vlans":    {"ipam.vlangroup"},
}

type view struct {
	Fields []string `json:"fields,omitempty" jsonschema:"Return only these fields, e.g. [\"id\",\"name\"]. Strongly recommended to keep responses small."`
	Brief  bool     `json:"brief,omitempty" jsonschema:"Return NetBox's minimal representation of each object."`
}

func (v view) apply(q url.Values) {
	if len(v.Fields) > 0 {
		q.Set("fields", strings.Join(v.Fields, ","))
	}
	if v.Brief {
		q.Set("brief", "true")
	}
}

type listQuery struct {
	Filters  map[string]any `json:"filters,omitempty" jsonschema:"NetBox filter parameters, e.g. {\"site\": \"home\", \"status\": [\"active\", \"planned\"], \"vid__gte\": 100}. An array sends the parameter once per value (OR). Use null for an unset relation, e.g. {\"vrf_id\": null}."`
	Limit    int            `json:"limit,omitempty" jsonschema:"Page size. Defaults to NetBox's page size (normally 50)."`
	Offset   int            `json:"offset,omitempty" jsonschema:"Number of results to skip."`
	Ordering string         `json:"ordering,omitempty" jsonschema:"Comma-separated fields to sort by; prefix with - for descending, e.g. \"-created,name\"."`
	view
}

func (l listQuery) values() (url.Values, error) {
	q := url.Values{}
	for k, v := range l.Filters {
		values, ok := v.([]any)
		if !ok {
			values = []any{v}
		}
		for _, v := range values {
			s, err := filterValue(v)
			if err != nil {
				return nil, fmt.Errorf("filter %q: %w", k, err)
			}
			q.Add(k, s)
		}
	}
	if l.Limit > 0 {
		q.Set("limit", strconv.Itoa(l.Limit))
	}
	if l.Offset > 0 {
		q.Set("offset", strconv.Itoa(l.Offset))
	}
	if l.Ordering != "" {
		q.Set("ordering", l.Ordering)
	}
	l.view.apply(q)
	return q, nil
}

func filterValue(v any) (string, error) {
	switch v := v.(type) {
	case nil:
		return "null", nil
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case json.Number:
		return v.String(), nil
	default:
		return "", fmt.Errorf("values must be strings, numbers, booleans, null or arrays of them, got %T", v)
	}
}

type getObjectsInput struct {
	ObjectType string `json:"object_type" jsonschema:"Object type as app_label.model, e.g. ipam.prefix or dcim.interface."`
	listQuery
}

type getObjectInput struct {
	ObjectType string `json:"object_type" jsonschema:"Object type as app_label.model."`
	ID         int    `json:"id" jsonschema:"Object ID."`
	view
}

type searchInput struct {
	Query       string   `json:"query" jsonschema:"Free-text search term, matched with each type's q filter."`
	ObjectTypes []string `json:"object_types,omitempty" jsonschema:"Object types to search. Defaults to common DCIM, IPAM, virtualization, circuit and tenancy types."`
	Limit       int      `json:"limit,omitempty" jsonschema:"Maximum results per object type. Defaults to 5."`
	view
}

type writeInput struct {
	ObjectType string           `json:"object_type" jsonschema:"Object type as app_label.model."`
	Objects    []map[string]any `json:"objects" jsonschema:"Objects in NetBox's REST format. A single object is sent as one object; several are sent as one bulk request, which NetBox applies atomically."`
}

type deleteInput struct {
	ObjectType string `json:"object_type" jsonschema:"Object type as app_label.model."`
	IDs        []int  `json:"ids" jsonschema:"IDs of the objects to delete. Several IDs are deleted in one atomic bulk request."`
}

type availableInput struct {
	Kind       string `json:"kind" jsonschema:"Resource to list: prefixes, ips or vlans."`
	ParentType string `json:"parent_type" jsonschema:"Parent object type: ipam.prefix (prefixes, ips), ipam.iprange (ips) or ipam.vlangroup (vlans)."`
	ParentID   int    `json:"parent_id" jsonschema:"Parent object ID."`
	Limit      int    `json:"limit,omitempty" jsonschema:"Maximum number of results."`
}

type allocateInput struct {
	Kind       string           `json:"kind" jsonschema:"Resource to allocate: prefixes, ips or vlans."`
	ParentType string           `json:"parent_type" jsonschema:"Parent object type: ipam.prefix (prefixes, ips), ipam.iprange (ips) or ipam.vlangroup (vlans)."`
	ParentID   int              `json:"parent_id" jsonschema:"Parent object ID."`
	Objects    []map[string]any `json:"objects" jsonschema:"One request per allocation. Prefixes require prefix_length; IPs and VLANs may be {} or set fields such as status, description or name (VLANs require name). Several are allocated in one request."`
}

func newServer(nb *netbox, version string, readOnly bool) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "netbox-mcp", Version: version}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_object_types",
		Description: "List the NetBox object types (app_label.model) that the other tools accept.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		types, err := nb.objectTypes(ctx, false)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(types)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_objects",
		Description: "List NetBox objects of one type with filters, field selection and pagination. Returns {count, results}.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getObjectsInput) (*mcp.CallToolResult, any, error) {
		endpoint, err := nb.endpoint(ctx, in.ObjectType)
		if err != nil {
			return nil, nil, err
		}
		return listResult(ctx, nb, endpoint, in.listQuery)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_object",
		Description: "Get one NetBox object by type and ID.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getObjectInput) (*mcp.CallToolResult, any, error) {
		endpoint, err := nb.endpoint(ctx, in.ObjectType)
		if err != nil {
			return nil, nil, err
		}
		q := url.Values{}
		in.view.apply(q)
		return rawResult(nb.do(ctx, http.MethodGet, detailPath(endpoint, in.ID), q, nil))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_objects",
		Description: "Search several NetBox object types at once with each type's free-text q filter. Returns matches per type, omitting types without matches; brief results unless fields are given.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, any, error) {
		return search(ctx, nb, in)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_changelogs",
		Description: "List NetBox change records (core.objectchange), newest first. Useful filters: changed_object_type (e.g. ipam.prefix), changed_object_id, user, action (create, update, delete), time_after, time_before, request_id.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listQuery) (*mcp.CallToolResult, any, error) {
		return listResult(ctx, nb, "api/core/object-changes/", in)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_available",
		Description: "List unallocated child prefixes or IP addresses within a prefix or IP range, or unused VLAN IDs within a VLAN group.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: availableSchema[availableInput](),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in availableInput) (*mcp.CallToolResult, any, error) {
		path, err := availablePath(ctx, nb, in.Kind, in.ParentType, in.ParentID)
		if err != nil {
			return nil, nil, err
		}
		q := url.Values{}
		if in.Limit > 0 {
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		raw, err := nb.do(ctx, http.MethodGet, path, q, nil)
		if err != nil || in.Limit <= 0 {
			return rawResult(raw, err)
		}

		// available-prefixes ignores limit, so enforce it here.
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, nil, fmt.Errorf("decoding available %s: %w", in.Kind, err)
		}
		return jsonResult(items[:min(in.Limit, len(items))])
	})

	if readOnly {
		return s
	}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_objects",
		Description: "Create one or more NetBox objects of one type. Returns the created object, or a list when several were given.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in writeInput) (*mcp.CallToolResult, any, error) {
		endpoint, err := nb.endpoint(ctx, in.ObjectType)
		if err != nil {
			return nil, nil, err
		}
		body, err := single(in.Objects)
		if err != nil {
			return nil, nil, err
		}
		return rawResult(nb.do(ctx, http.MethodPost, endpoint, nil, body))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "update_objects",
		Description: "Partially update (PATCH) one or more NetBox objects of one type. Each object must include id and only the fields to change.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in writeInput) (*mcp.CallToolResult, any, error) {
		endpoint, err := nb.endpoint(ctx, in.ObjectType)
		if err != nil {
			return nil, nil, err
		}
		for i, o := range in.Objects {
			if id, ok := o["id"].(float64); !ok || id != float64(int(id)) {
				return nil, nil, fmt.Errorf("objects[%d] needs an integer id", i)
			}
		}
		body, err := single(in.Objects)
		if err != nil {
			return nil, nil, err
		}
		if len(in.Objects) == 1 {
			endpoint = detailPath(endpoint, int(in.Objects[0]["id"].(float64)))
		}
		return rawResult(nb.do(ctx, http.MethodPatch, endpoint, nil, body))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_objects",
		Description: "Delete NetBox objects of one type by ID.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in deleteInput) (*mcp.CallToolResult, any, error) {
		endpoint, err := nb.endpoint(ctx, in.ObjectType)
		if err != nil {
			return nil, nil, err
		}
		switch len(in.IDs) {
		case 0:
			return nil, nil, errors.New("ids must not be empty")
		case 1:
			_, err = nb.do(ctx, http.MethodDelete, detailPath(endpoint, in.IDs[0]), nil, nil)
		default:
			body := make([]map[string]int, len(in.IDs))
			for i, id := range in.IDs {
				body[i] = map[string]int{"id": id}
			}
			_, err = nb.do(ctx, http.MethodDelete, endpoint, nil, body)
		}
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(map[string][]int{"deleted": in.IDs})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "allocate_available",
		Description: "Allocate and create the next available child prefixes, IP addresses or VLANs within a parent. Returns the created object, or a list when several were requested.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
		InputSchema: availableSchema[allocateInput](),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in allocateInput) (*mcp.CallToolResult, any, error) {
		path, err := availablePath(ctx, nb, in.Kind, in.ParentType, in.ParentID)
		if err != nil {
			return nil, nil, err
		}
		body, err := single(in.Objects)
		if err != nil {
			return nil, nil, err
		}
		return rawResult(nb.do(ctx, http.MethodPost, path, nil, body))
	})

	return s
}

// single unwraps a one-element list so that NetBox returns a single object;
// longer lists are sent as a bulk request.
func single(objects []map[string]any) (any, error) {
	switch len(objects) {
	case 0:
		return nil, errors.New("objects must not be empty")
	case 1:
		return objects[0], nil
	default:
		return objects, nil
	}
}

func availablePath(ctx context.Context, nb *netbox, kind, parentType string, parentID int) (string, error) {
	parents, ok := availableParents[kind]
	if !ok {
		return "", fmt.Errorf("kind must be prefixes, ips or vlans, got %q", kind)
	}
	if !slices.Contains(parents, parentType) {
		return "", fmt.Errorf("available %s are not offered by %q; use one of %v", kind, parentType, parents)
	}
	endpoint, err := nb.endpoint(ctx, parentType)
	if err != nil {
		return "", err
	}
	return detailPath(endpoint, parentID) + "available-" + kind + "/", nil
}

// availableSchema constrains kind and parent_type to the supported values so
// clients can present them as choices.
func availableSchema[T any]() *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	s.Properties["kind"].Enum = []any{"prefixes", "ips", "vlans"}
	s.Properties["parent_type"].Enum = []any{"ipam.prefix", "ipam.iprange", "ipam.vlangroup"}
	return s
}

func listResult(ctx context.Context, nb *netbox, endpoint string, in listQuery) (*mcp.CallToolResult, any, error) {
	q, err := in.values()
	if err != nil {
		return nil, nil, err
	}
	p, err := nb.list(ctx, endpoint, q)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(p)
}

func search(ctx context.Context, nb *netbox, in searchInput) (*mcp.CallToolResult, any, error) {
	if in.Query == "" {
		return nil, nil, errors.New("query must not be empty")
	}
	types := in.ObjectTypes
	if len(types) == 0 {
		types = defaultSearchTypes
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 5
	}
	v := in.view
	if len(v.Fields) == 0 {
		v.Brief = true
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		matches = map[string]page{}
		failed  = map[string]string{}
	)
	for _, t := range types {
		wg.Go(func() {
			p, err := func() (page, error) {
				endpoint, err := nb.endpoint(ctx, t)
				if err != nil {
					return page{}, err
				}
				q := url.Values{"q": {in.Query}, "limit": {strconv.Itoa(limit)}}
				v.apply(q)
				return nb.list(ctx, endpoint, q)
			}()

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed[t] = err.Error()
			} else if p.Count > 0 {
				matches[t] = p
			}
		})
	}
	wg.Wait()

	// Report per-type failures, such as a missing view permission, alongside
	// the matches from the other types.
	out := map[string]any{"matches": matches}
	if len(failed) > 0 {
		out["errors"] = failed
	}
	return jsonResult(out)
}

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, nil, err
	}
	return rawResult(bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil)
}

// rawResult returns NetBox's JSON as text content only; duplicating it as
// structured content would double the response size.
func rawResult(raw json.RawMessage, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	if raw == nil {
		raw = json.RawMessage("null")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
}
