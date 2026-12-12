package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The committed copy must only mention what an SDK uses, and every reference must resolve.
func TestCommittedSpecIsSelfContained(t *testing.T) {
	raw, err := os.ReadFile("../../spec/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, banned := range []string{"/admin/", "adminKey", "bearerSession", "/auth/", "/me/", "/organizations"} {
		if strings.Contains(text, banned) {
			t.Errorf("spec/openapi.yaml mentions %q", banned)
		}
	}
	for _, m := range refPattern.FindAllStringSubmatch(text, -1) {
		if !regexp.MustCompile(`(?m)^    ` + m[2] + `:\r?$`).MatchString(text) {
			t.Errorf("reference to %s/%s does not resolve", m[1], m[2])
		}
	}
}

func TestFilterKeepsOnlyTaggedOperations(t *testing.T) {
	in := "# x\nopenapi: 3.1.0\ntags:\n- name: sdk\n- name: website\n- name: public\n- name: admin\n- name: system\ninfo:\n  description: 'a\n\n\n    **Tags.** x\n\n\n    b'\npaths:\n" +
		"  /a:\n    get:\n      tags:\n      - sdk\n      responses:\n        '200':\n          $ref: '#/components/schemas/Used'\n    post:\n      tags:\n      - website\n" +
		"  /b:\n    get:\n      tags:\n      - admin\ncomponents:\n  schemas:\n    Used:\n      type: object\n    Unused:\n      type: object\n"
	// The header lines the tool rewrites must exist; this input only tests path and component filtering.
	in = "# Ulnivo HTTP API. Checked against the real routes by internal/app/openapi_routes_test.go.\n" + in
	out, err := filterOpenAPI(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/a:", "get:", "Used:"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, bad := range []string{"/b:", "post:", "Unused:"} {
		if strings.Contains(out, bad) {
			t.Errorf("still has %q in\n%s", bad, out)
		}
	}
}
