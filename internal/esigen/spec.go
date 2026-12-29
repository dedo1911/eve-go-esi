package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The part of OpenAPI 3.1 that ESI uses.

type spec struct {
	OpenAPI string `json:"openapi"`
	Info    struct {
		Version string `json:"version"`
	} `json:"info"`
	Paths      map[string]map[string]json.RawMessage `json:"paths"`
	Components struct {
		Parameters      map[string]parameter       `json:"parameters"`
		RawSchemas      map[string]json.RawMessage `json:"schemas"`
		SecuritySchemes map[string]struct {
			Flows struct {
				AuthorizationCode struct {
					Scopes map[string]string `json:"scopes"`
				} `json:"authorizationCode"`
			} `json:"flows"`
		} `json:"securitySchemes"`

		schemas    map[string]*schema
		rawSchemas map[string]json.RawMessage
	} `json:"components"`

	ops []*operation
}

type operation struct {
	ID          string                `json:"operationId"`
	Summary     string                `json:"summary"`
	Description string                `json:"description"`
	Tags        []string              `json:"tags"`
	Parameters  []parameter           `json:"parameters"`
	Security    []map[string][]string `json:"security"`
	RequestBody *struct {
		Required bool    `json:"required"`
		Content  content `json:"content"`
	} `json:"requestBody"`
	Responses map[string]struct {
		Content content                    `json:"content"`
		Headers map[string]json.RawMessage `json:"headers"`
	} `json:"responses"`
	CacheAge  int `json:"x-cache-age"`
	RateLimit *struct {
		Group     string `json:"group"`
		MaxTokens int    `json:"max-tokens"`
		Window    string `json:"window-size"`
	} `json:"x-rate-limit"`
	RequiredRoles []string `json:"x-required-roles"`

	method, path string
	raw          []byte
}

type content map[string]struct {
	Schema *schema `json:"schema"`
}

type parameter struct {
	Ref         string  `json:"$ref"`
	Name        string  `json:"name"`
	In          string  `json:"in"`
	Description string  `json:"description"`
	Required    bool    `json:"required"`
	Explode     *bool   `json:"explode"`
	Style       string  `json:"style"`
	Schema      *schema `json:"schema"`
}

type schema struct {
	Ref         string             `json:"$ref"`
	Title       string             `json:"title"`
	Description string             `json:"description"`
	Type        typeList           `json:"type"`
	Format      string             `json:"format"`
	Enum        []any              `json:"enum"`
	EnumDocs    []string           `json:"x-enum-descriptions"`
	Default     any                `json:"default"`
	Properties  map[string]*schema `json:"properties"`
	Required    []string           `json:"required"`
	Items       *schema            `json:"items"`
	OneOf       []*schema          `json:"oneOf"`
	AnyOf       []*schema          `json:"anyOf"`
	AllOf       []*schema          `json:"allOf"`
	Additional  json.RawMessage    `json:"additionalProperties"`
	CommonModel any                `json:"x-common-model"`
}

// typeList is JSON Schema's type: one name, or a list when null is allowed.
type typeList struct {
	Name     string
	Nullable bool
}

func (t *typeList) UnmarshalJSON(b []byte) error {
	if json.Unmarshal(b, &t.Name) == nil {
		return nil
	}
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return err
	}
	for _, n := range names {
		switch {
		case n == "null":
			t.Nullable = true
		case t.Name != "":
			return fmt.Errorf("unsupported type union %s", b)
		default:
			t.Name = n
		}
	}
	return nil
}

func parseSpec(raw []byte) (*spec, error) {
	var s spec
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(s.OpenAPI, "3.") || s.Info.Version == "" || len(s.Paths) == 0 {
		return nil, errors.New("not an ESI OpenAPI document")
	}
	s.Components.schemas = map[string]*schema{}
	s.Components.rawSchemas = map[string]json.RawMessage{}
	for name, raw := range s.Components.RawSchemas {
		sc := new(schema)
		if err := json.Unmarshal(raw, sc); err != nil {
			return nil, fmt.Errorf("schema %s: %w", name, err)
		}
		s.Components.schemas[name] = sc
		c, err := canonical(raw, "")
		if err != nil {
			return nil, err
		}
		s.Components.rawSchemas[name] = c
	}
	ids := map[string]bool{}
	for path, item := range s.Paths {
		for method, raw := range item {
			switch method {
			case "get", "post", "put", "delete", "patch":
			default:
				return nil, fmt.Errorf("%s: unsupported path item key %q", path, method)
			}
			op := &operation{method: method, path: path}
			if err := json.Unmarshal(raw, op); err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, path, err)
			}
			if op.ID == "" || ids[op.ID] {
				return nil, fmt.Errorf("%s %s: missing or duplicate operationId %q", method, path, op.ID)
			}
			ids[op.ID] = true
			c, err := canonical(raw, "")
			if err != nil {
				return nil, err
			}
			op.raw = c
			for i, p := range op.Parameters {
				if p.Ref == "" {
					continue
				}
				name := strings.TrimPrefix(p.Ref, "#/components/parameters/")
				target, ok := s.Components.Parameters[name]
				if !ok {
					return nil, fmt.Errorf("%s: unknown parameter %s", op.ID, p.Ref)
				}
				op.Parameters[i] = target
			}
			s.ops = append(s.ops, op)
		}
	}
	slices.SortFunc(s.ops, func(a, b *operation) int { return strings.Compare(a.ID, b.ID) })
	return &s, nil
}

func (s *spec) operations() []*operation { return s.ops }
