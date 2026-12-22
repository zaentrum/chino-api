package http

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v2"
)

// openapi.yaml is served as it is written, so nothing else reads it: it has
// to parse, name no key twice in a mapping, and point every $ref at
// something that is there.
func TestOpenAPIParsesAndItsRefsResolve(t *testing.T) {
	var doc any
	if err := yaml.UnmarshalStrict(openapi, &doc); err != nil {
		t.Fatalf("openapi.yaml: %v", err)
	}
	refs := 0
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[any]any:
			for key, value := range n {
				if key == "$ref" {
					refs++
					if ref := fmt.Sprint(value); !resolves(doc, ref) {
						t.Errorf("openapi.yaml: $ref %q points at nothing", ref)
					}
				}
				walk(value)
			}
		case []any:
			for _, value := range n {
				walk(value)
			}
		}
	}
	walk(doc)
	if refs == 0 {
		t.Error("openapi.yaml: no $ref was found")
	}
}

// resolves is whether ref, a JSON pointer within doc ("#/a/b"), points at
// something.
func resolves(doc any, ref string) bool {
	pointer, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return false
	}
	at := doc
	for _, part := range strings.Split(pointer, "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		var next any
		switch n := at.(type) {
		case map[any]any:
			for key, value := range n {
				if fmt.Sprint(key) == part {
					next = value
				}
			}
		case []any:
			if i, err := strconv.Atoi(part); err == nil && i >= 0 && i < len(n) {
				next = n[i]
			}
		}
		if next == nil {
			return false
		}
		at = next
	}
	return true
}
