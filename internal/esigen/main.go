// Command esigen regenerates the client from ESI's OpenAPI document.
//
// Run it from the module root:
//
//	go run ./internal/esigen                    newest compatibility date
//	go run ./internal/esigen -date 2026-11-19   a specific date
//	go run ./internal/esigen -offline           from spec/openapi.json as committed
//
// It prints which operations were added, removed or changed compared with the
// spec that was on disk. A construct it does not know how to translate is an
// error, and in that case it writes nothing.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	esiURL   = "https://esi.evetech.net"
	specFile = "spec/openapi.json"
)

func main() {
	date := flag.String("date", "", "compatibility date to generate for (default: the newest ESI lists)")
	offline := flag.Bool("offline", false, "generate from "+specFile+" without downloading")
	flag.Parse()
	if err := run(*date, *offline); err != nil {
		fmt.Fprintln(os.Stderr, "esigen:", err)
		os.Exit(1)
	}
}

func run(date string, offline bool) error {
	if offline && date != "" {
		return errors.New("-date and -offline exclude each other")
	}
	mod, err := os.ReadFile("go.mod")
	if err != nil || !bytes.Contains(mod, []byte("module github.com/dedo1911/eve-go-esi\n")) {
		return errors.New("run it from the root of the eve-go-esi module")
	}
	old, err := os.ReadFile(specFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	raw := old
	if !offline {
		if date == "" {
			if date, err = newestDate(); err != nil {
				return err
			}
		}
		if raw, err = fetch("/meta/openapi.json?compatibility_date=" + url.QueryEscape(date)); err != nil {
			return err
		}
	}
	if len(raw) == 0 {
		return errors.New(specFile + " is missing; run without -offline")
	}

	doc, err := parseSpec(raw)
	if err != nil {
		return err
	}
	if date != "" && doc.Info.Version != date {
		return fmt.Errorf("asked ESI for %s, got the spec of %s", date, doc.Info.Version)
	}
	taken, err := handWritten(".")
	if err != nil {
		return err
	}
	files, err := generate(doc, taken)
	if err != nil {
		return err
	}

	if len(old) > 0 && !offline {
		oldDoc, err := parseSpec(old)
		if err != nil {
			return fmt.Errorf("%s: %w", specFile, err)
		}
		report(os.Stdout, oldDoc, doc)
	}

	stale, err := filepath.Glob("gen_*.go")
	if err != nil {
		return err
	}
	for _, name := range stale {
		if _, ok := files[name]; !ok {
			if err := os.Remove(name); err != nil {
				return err
			}
		}
	}
	for name, src := range files {
		if err := os.WriteFile(name, src, 0o644); err != nil {
			return err
		}
	}
	if !offline {
		// Decoding into any and back sorts the keys, so a new spec diffs
		// against the old one line by line.
		pretty, err := canonical(raw, "\t")
		if err != nil {
			return err
		}
		if err := os.WriteFile(specFile, append(pretty, '\n'), 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("%s: %d operations in %d files\n", doc.Info.Version, len(doc.operations()), len(files))
	return nil
}

// handWritten lists what the package declares outside the generated files, with
// methods as "Type.Method".
func handWritten(dir string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, path := range paths {
		if base := filepath.Base(path); strings.HasPrefix(base, "gen_") || strings.HasSuffix(base, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				name := d.Name.Name
				if d.Recv != nil {
					t := d.Recv.List[0].Type
					if star, ok := t.(*ast.StarExpr); ok {
						t = star.X
					}
					if id, ok := t.(*ast.Ident); ok {
						name = id.Name + "." + name
					}
				}
				names = append(names, name)
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					switch sp := sp.(type) {
					case *ast.TypeSpec:
						names = append(names, sp.Name.Name)
					case *ast.ValueSpec:
						for _, id := range sp.Names {
							names = append(names, id.Name)
						}
					}
				}
			}
		}
	}
	return names, nil
}

func newestDate() (string, error) {
	raw, err := fetch("/meta/compatibility-dates")
	if err != nil {
		return "", err
	}
	var body struct {
		Dates []string `json:"compatibility_dates"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", err
	}
	if len(body.Dates) == 0 {
		return "", errors.New("ESI lists no compatibility dates")
	}
	return slices.Max(body.Dates), nil
}

func fetch(path string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, esiURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "eve-go-esi-generator (+https://github.com/dedo1911/eve-go-esi)")
	client := &http.Client{Timeout: time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	return body, nil
}

func canonical(raw []byte, indent string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// report lists what moved between two specs.
func report(w io.Writer, old, cur *spec) {
	index := func(s *spec) map[string]string {
		m := map[string]string{}
		for _, o := range s.operations() {
			m["operation "+o.ID+" ("+strings.ToUpper(o.method)+" "+o.path+")"] = string(o.raw)
		}
		for name, raw := range s.Components.rawSchemas {
			m["schema "+name] = string(raw)
		}
		return m
	}
	a, b := index(old), index(cur)
	var lines []string
	for k, v := range b {
		if prev, ok := a[k]; !ok {
			lines = append(lines, "added   "+k)
		} else if prev != v {
			lines = append(lines, "changed "+k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			lines = append(lines, "removed "+k)
		}
	}
	slices.Sort(lines)
	fmt.Fprintf(w, "%s -> %s: %d differences\n", old.Info.Version, cur.Info.Version, len(lines))
	for _, l := range lines {
		fmt.Fprintln(w, "  "+l)
	}
}
