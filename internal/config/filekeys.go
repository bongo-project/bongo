package config

import (
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// FileKeys records which keys the configuration file set explicitly, keyed by
// the schema path Diff uses (hcl tag names joined with ".", no block labels).
// The web-editable settings treat such a key as authoritative: the stored
// value is ignored for it.
//
// It is deliberately not a field of Config: Diff reflects over every Config
// field, and an untagged or unexported field would be reported as an
// unclassified key or panic.
//
// A block that carries labels (`zone "x" { ... }`, `stage "antispam" { ... }`)
// marks its own path, so a file that names any zone owns the whole zone list.
// An empty block with no label marks nothing.
type FileKeys map[string]bool

// Has reports whether the file set key. A nil FileKeys has none.
func (k FileKeys) Has(key string) bool { return k != nil && k[key] }

// ParseFileKeys walks the HCL source and returns the attributes it sets.
// Parser detail is never returned in the error text (it can echo source).
func ParseFileKeys(path string, src []byte) (FileKeys, error) {
	f, diags := hclparse.NewParser().ParseHCL(src, path)
	if diags.HasErrors() || f == nil {
		return nil, fmt.Errorf("parsing config file keys: %s", firstSummary(diags))
	}
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("parsing config file keys: unexpected body type")
	}
	keys := FileKeys{}
	walkFileKeys(body, "", keys)
	return keys, nil
}

func firstSummary(diags hcl.Diagnostics) string {
	for _, d := range diags {
		return d.Summary
	}
	return "unknown error"
}

func walkFileKeys(body *hclsyntax.Body, path string, out FileKeys) {
	for name := range body.Attributes {
		out[joinPath(path, name)] = true
	}
	for _, b := range body.Blocks {
		p := joinPath(path, b.Type)
		if len(b.Labels) > 0 {
			out[p] = true
		}
		walkFileKeys(b.Body, p, out)
	}
}
