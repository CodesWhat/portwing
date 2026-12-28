// SPDX-License-Identifier: MIT

package server

import (
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestOpenAPIProtectedResponses(t *testing.T) {
	t.Parallel()
	spec, err := os.Open("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer spec.Close()

	type response struct {
		Ref         string `yaml:"$ref"`
		Description string
		Content     map[string]yaml.Node
		Headers     map[string]yaml.Node
	}
	type operation struct {
		Security  []map[string][]string
		Responses map[string]response
	}
	var doc struct {
		Components struct{ Responses map[string]response }
		Paths      map[string]map[string]yaml.Node
	}
	if err := yaml.NewDecoder(spec).Decode(&doc); err != nil {
		t.Fatal(err)
	}

	const prefix = "#/components/responses/"
	protected := 0
	for path, methods := range doc.Paths {
		for method, node := range methods {
			switch method {
			case "get", "post", "delete", "head", "put", "patch", "options", "trace":
			default:
				continue
			}
			var op operation
			if err := node.Decode(&op); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			if len(op.Security) == 0 {
				continue
			}
			protected++
			if !slices.ContainsFunc(op.Security, func(scheme map[string][]string) bool {
				_, ok := scheme["ed25519Signature"]
				return ok
			}) {
				t.Errorf("%s %s: missing Ed25519 authentication", method, path)
			}
			for _, code := range []string{"403", "408", "413", "503"} {
				ref := op.Responses[code].Ref
				name, ok := strings.CutPrefix(ref, prefix)
				component := doc.Components.Responses[name]
				if !ok || component.Description == "" {
					t.Errorf("%s %s: missing shared %s response (ref %q)", method, path, code, ref)
					continue
				}
				switch code {
				case "403":
					_, jsonBody := component.Content["application/json"]
					if !readonlyAllowed(strings.ToUpper(method), path) && !jsonBody {
						t.Errorf("%s %s: 403 omits readonly role rejection", method, path)
					}
				case "408", "413":
					if (code == "408" && name != "SignedBodyTimeout") || (code == "413" && name != "SignedBodyTooLarge") {
						t.Errorf("%s %s: %s omits signed body errors", method, path, code)
					}
				case "503":
					if _, ok := component.Headers["Retry-After"]; !ok {
						t.Errorf("%s %s: 503 omits Retry-After", method, path)
					}
				}
			}
		}
	}
	if protected == 0 {
		t.Fatal("no protected operations in OpenAPI document")
	}
}
