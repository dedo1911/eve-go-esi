package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The committed client must be what the committed spec generates.
func TestGeneratedFilesAreCurrent(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, specFile))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	taken, err := handWritten(root)
	if err != nil {
		t.Fatal(err)
	}
	files, err := generate(doc, taken)
	if err != nil {
		t.Fatal(err)
	}
	onDisk, _ := filepath.Glob(filepath.Join(root, "gen_*.go"))
	if len(onDisk) != len(files) {
		t.Errorf("%d generated files on disk, want %d", len(onDisk), len(files))
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Error(err)
		} else if !bytes.Equal(got, want) {
			t.Errorf("%s is out of date: run go run ./internal/esigen -offline", name)
		}
	}
}

func generateFor(t *testing.T, responseSchema, schemas string, taken ...string) (string, error) {
	t.Helper()
	doc, err := parseSpec([]byte(`{"openapi":"3.1.0","info":{"version":"2030-01-01"},
		"paths":{"/things":{"get":{"operationId":"GetThings","summary":"Things","tags":["Things"],
			"responses":{"200":{"content":{"application/json":{"schema":` + responseSchema + `}}}}}}},
		"components":{"schemas":{` + schemas + `}}}`))
	if err != nil {
		return "", err
	}
	files, err := generate(doc, taken)
	return string(files["gen_types.go"]) + string(files["gen_things.go"]), err
}

func TestSchemas(t *testing.T) {
	for name, tc := range map[string]struct{ schema, schemas, want string }{
		"optional":  {`{"type":"object","properties":{"a_id":{"type":"integer"}}}`, "", "AID *int64 `json:\"a_id,omitzero\"`"},
		"nullable":  {`{"type":"object","required":["a"],"properties":{"a":{"type":["boolean","null"]}}}`, "", "A *bool `json:\"a\"`"},
		"any":       {`{"type":"object","required":["a"],"properties":{"a":{}}}`, "", "A json.RawMessage `json:\"a\"`"},
		"union":     {`{"oneOf":[{"type":"object","properties":{"x":{"type":"string"}}},{"type":"object","properties":{"y":{"type":"string"}}}]}`, "", "Exactly one field is set."},
		"recursive": {`{"$ref":"#/components/schemas/Node"}`, `"Node":{"type":"object","properties":{"next":{"$ref":"#/components/schemas/Node"}}}`, "Next *Node"},
	} {
		src, err := generateFor(t, tc.schema, tc.schemas)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if !strings.Contains(src, tc.want) {
			t.Errorf("%s: no %q in\n%s", name, tc.want, src)
		}
	}
}

func TestUnknownConstructsFail(t *testing.T) {
	for want, schema := range map[string]string{
		"anyOf and allOf":     `{"allOf":[{"type":"object"}]}`,
		"unsupported type":    `{"type":"string","format":"byte"}`,
		"oneOf with":          `{"oneOf":[{"type":"string"}]}`,
		"both need the field": `{"type":"object","properties":{"a_b":{"type":"string"},"a-b":{"type":"string"}}}`,
		"unknown reference":   `{"$ref":"#/components/schemas/Nope"}`,
	} {
		if _, err := generateFor(t, schema, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
	if _, err := generateFor(t, `{"$ref":"#/components/schemas/Client"}`, `"Client":{"type":"object","properties":{"a":{"type":"string"}}}`, "Client"); err == nil {
		t.Error("a schema took the name of a hand-written type")
	}
}

func TestReport(t *testing.T) {
	parse := func(paths string) *spec {
		doc, err := parseSpec([]byte(`{"openapi":"3.1.0","info":{"version":"2030-01-01"},"paths":{` + paths + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	var b strings.Builder
	report(&b,
		parse(`"/a":{"get":{"operationId":"GetA"}},"/b":{"get":{"operationId":"GetB"}}`),
		parse(`"/b":{"get":{"operationId":"GetB","summary":"new"}},"/c":{"get":{"operationId":"GetC"}}`))
	for _, want := range []string{"added   operation GetC", "changed operation GetB", "removed operation GetA", "3 differences"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
}

func TestNames(t *testing.T) {
	for in, want := range map[string]string{
		"character_id": "CharacterID", "GetMarketsRegionIdOrders": "GetMarketsRegionIDOrders",
		"contact_ids": "ContactIDs", "Faction Warfare": "FactionWarfare", "#ff6600": "Ff6600", "SolarSystemID": "SolarSystemID",
	} {
		if got := exported(in); got != want {
			t.Errorf("exported(%q) = %q, want %q", in, got, want)
		}
	}
	if got := local("type"); got != "type_" {
		t.Errorf("local(type) = %q", got)
	}
}
