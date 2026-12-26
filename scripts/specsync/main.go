// Command specsync copies the public part of the Ulnivo spec from the backend repository into spec/.
//
// It keeps only the operations tagged "sdk" in openapi.yaml, drops components nothing refers to any more,
// and copies WIRE-FORMAT.md and vectors.json unchanged.
//
//	go run ./scripts/specsync -src <backend>/spec
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func main() {
	src := flag.String("src", "", "the backend's spec folder")
	dst := flag.String("dst", "spec", "where to write the copy")
	flag.Parse()
	if *src == "" {
		fmt.Fprintln(os.Stderr, "specsync: -src is required")
		os.Exit(2)
	}
	if err := run(*src, *dst); err != nil {
		fmt.Fprintln(os.Stderr, "specsync:", err)
		os.Exit(1)
	}
}

func run(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"WIRE-FORMAT.md", "vectors.json"} {
		text, err := readText(filepath.Join(src, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dst, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	text, err := readText(filepath.Join(src, "openapi.yaml"))
	if err != nil {
		return err
	}
	out, err := filterOpenAPI(text)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dst, "openapi.yaml"), []byte(out), 0o644)
}

// readText reads a file with plain line feeds: a checkout on Windows may have CRLF line ends.
func readText(path string) (string, error) {
	raw, err := os.ReadFile(path)
	return strings.ReplaceAll(string(raw), "\r\n", "\n"), err
}

var refPattern = regexp.MustCompile(`\$ref: '#/components/(\w+)/(\w+)'`)

// section is a block of lines that starts at an indented key.
type section struct {
	key   string
	lines []string
}

// splitBlocks cuts lines into blocks that each start at a line indented exactly indent spaces.
func splitBlocks(lines []string, indent int) (head []string, blocks []section) {
	prefix := strings.Repeat(" ", indent)
	for _, l := range lines {
		isStart := strings.HasPrefix(l, prefix) && len(l) > indent && l[indent] != ' ' && l[indent] != '#' && strings.HasSuffix(strings.TrimRight(l, " "), ":")
		switch {
		case isStart:
			blocks = append(blocks, section{key: strings.TrimSuffix(strings.TrimSpace(l), ":"), lines: []string{l}})
		case len(blocks) == 0:
			head = append(head, l)
		default:
			blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, l)
		}
	}
	return head, blocks
}

func filterOpenAPI(text string) (string, error) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	pathsAt, componentsAt := indexOf(lines, "paths:"), indexOf(lines, "components:")
	if pathsAt < 0 || componentsAt < pathsAt {
		return "", fmt.Errorf("openapi.yaml has no paths: and components: sections")
	}
	header, pathLines, compLines := lines[:pathsAt], lines[pathsAt+1:componentsAt], lines[componentsAt+1:]

	_, paths := splitBlocks(pathLines, 2)
	var kept []string
	for _, p := range paths {
		_, methods := splitBlocks(p.lines[1:], 4)
		var keptMethods []string
		for _, m := range methods {
			if hasTag(m.lines, "sdk") {
				keptMethods = append(keptMethods, m.lines...)
			}
		}
		if len(keptMethods) > 0 {
			kept = append(kept, p.lines[0])
			kept = append(kept, keptMethods...)
		}
	}
	kept = withoutLines(kept, "- bearerSession: []")
	if len(kept) == 0 {
		return "", fmt.Errorf("no operation is tagged sdk")
	}

	compHead, kinds := splitBlocks(compLines, 2)
	byKind := map[string]map[string]section{}
	order := map[string][]string{}
	kindHead := map[string][]string{}
	for _, k := range kinds {
		h, items := splitBlocks(k.lines[1:], 4)
		kindHead[k.key] = h
		byKind[k.key] = map[string]section{}
		for _, it := range items {
			byKind[k.key][it.key] = it
			order[k.key] = append(order[k.key], it.key)
		}
	}
	// Follow references from the kept paths until nothing new is needed.
	need := map[string]bool{}
	queue := refsIn(kept)
	for len(queue) > 0 {
		r := queue[0]
		queue = queue[1:]
		if need[r] {
			continue
		}
		need[r] = true
		kind, name, _ := strings.Cut(r, "/")
		if item, ok := byKind[kind][name]; ok {
			queue = append(queue, refsIn(item.lines)...)
		}
	}
	body := strings.Join(kept, "\n")
	var comp []string
	comp = append(comp, compHead...)
	for _, k := range kinds {
		var items []string
		for _, name := range order[k.key] {
			if k.key == "securitySchemes" {
				if !strings.Contains(body, name+":") {
					continue
				}
			} else if !need[k.key+"/"+name] {
				continue
			}
			items = append(items, byKind[k.key][name].lines...)
		}
		if len(items) > 0 {
			comp = append(comp, k.lines[0])
			comp = append(comp, kindHead[k.key]...)
			comp = append(comp, items...)
		}
	}

	head := strings.Join(header, "\n")
	for _, r := range [][2]string{
		{"# Ulnivo HTTP API. Checked against the real routes by internal/app/openapi_routes_test.go.", "# Ulnivo HTTP API: the endpoints an app, script or SDK uses with an API token."},
		{"\n- name: website\n- name: public\n- name: admin\n- name: system", ""},
	} {
		if !strings.Contains(head, r[0]) {
			return "", fmt.Errorf("openapi.yaml header changed, update specsync: %q not found", r[0])
		}
		head = strings.Replace(head, r[0], r[1], 1)
	}
	head = dropParagraph(head, "**Tags.**")
	head = strings.Replace(head, " Website: `Authorization: Bearer <access token>` from `/auth/login`. Admin: `X-API-Key`.", "", 1)
	head = regexp.MustCompile(`\n[ ]+\n\n\n`).ReplaceAllString(head, "\n\n\n")
	out := head + "\npaths:\n" + strings.Join(kept, "\n") + "\ncomponents:\n" + strings.Join(comp, "\n") + "\n"
	for _, banned := range []string{"/admin/", "adminKey", "bearerSession", "- website", "- admin"} {
		if strings.Contains(out, banned) {
			return "", fmt.Errorf("the filtered spec still mentions %q; update specsync", banned)
		}
	}
	return out, nil
}

func indexOf(lines []string, line string) int {
	for i, l := range lines {
		if l == line {
			return i
		}
	}
	return -1
}

// hasTag reports whether the operation block lists tag under tags:.
func hasTag(lines []string, tag string) bool {
	in := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case t == "tags:":
			in = true
		case in && strings.HasPrefix(t, "- "):
			if strings.TrimPrefix(t, "- ") == tag {
				return true
			}
		case in:
			return false
		}
	}
	return false
}

func refsIn(lines []string) []string {
	var refs []string
	for _, m := range refPattern.FindAllStringSubmatch(strings.Join(lines, "\n"), -1) {
		refs = append(refs, m[1]+"/"+m[2])
	}
	return refs
}

// dropParagraph removes the blank-line separated paragraph that starts with marker.
func dropParagraph(text, marker string) string {
	i := strings.Index(text, marker)
	if i < 0 {
		return text
	}
	end := strings.Index(text[i:], "\n\n")
	if end < 0 {
		return text
	}
	return text[:i] + strings.TrimLeft(text[i+end+2:], " \n")
}

// withoutLines drops every line whose text, trimmed, equals drop.
func withoutLines(lines []string, drop string) []string {
	var out []string
	for _, l := range lines {
		if strings.TrimSpace(l) != drop {
			out = append(out, l)
		}
	}
	return out
}
