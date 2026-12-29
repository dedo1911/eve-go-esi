package main

import (
	"go/token"
	"strings"
	"unicode"
)

// initialisms are the words Go style writes in capitals.
var initialisms = map[string]string{
	"id": "ID", "ids": "IDs", "url": "URL", "html": "HTML", "uuid": "UUID",
	"isk": "ISK", "npc": "NPC", "skinr": "SKINR", "lp": "LP", "cspa": "CSPA",
	"plex": "PLEX", "esi": "ESI", "ui": "UI",
}

// words splits snake_case, kebab-case, "Title Case" and PascalCase names.
func words(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = nil
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if !unicode.IsUpper(prev) || nextLower {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// exported turns a spec name into an exported Go identifier part.
func exported(s string) string {
	var b strings.Builder
	for _, w := range words(s) {
		if up, ok := initialisms[strings.ToLower(w)]; ok {
			b.WriteString(up)
			continue
		}
		b.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	return b.String()
}

// reserved are the names the generated method bodies use themselves.
var reserved = map[string]bool{"c": true, "ctx": true, "body": true, "params": true, "opts": true, "q": true, "url": true}

// local turns a spec name into a parameter name.
func local(s string) string {
	ws := words(s)
	name := strings.ToLower(ws[0]) + exported(strings.Join(ws[1:], "_"))
	if token.IsKeyword(name) || reserved[name] {
		name += "_"
	}
	return name
}
