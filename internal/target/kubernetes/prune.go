package kubernetes

import (
	"bytes"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// PruneLabel identifies resources managed for a target. Reviewed deletion
// uses the exact ownership annotation and object identities.
const PruneLabel = "rollops.klarlabs.de/target"

var nonLabel = regexp.MustCompile(`[^a-z0-9._-]+`)

// labelValue derives a DNS-1123-safe label value (<=63 chars) from a target ref.
func labelValue(ref string) string {
	v := nonLabel.ReplaceAllString(strings.ToLower(ref), "-")
	v = strings.Trim(v, "-._")
	if len(v) > 63 {
		v = v[:63]
	}
	if v == "" {
		v = "rollops"
	}
	return v
}

// markManifest stamps a target label and optional exact ownership annotation
// on each YAML document without changing workload selectors.
func markManifest(manifest []byte, label, owner string) ([]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if doc == nil {
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
			doc["metadata"] = meta
		}
		labels, _ := meta["labels"].(map[string]any)
		if labels == nil {
			labels = map[string]any{}
			meta["labels"] = labels
		}
		labels[PruneLabel] = label
		if owner != "" {
			annotations, _ := meta["annotations"].(map[string]any)
			if annotations == nil {
				annotations = map[string]any{}
				meta["annotations"] = annotations
			}
			annotations[pruneOwnershipAnnotation] = owner
		}
		if err := enc.Encode(doc); err != nil {
			return nil, err
		}
	}
	_ = enc.Close()
	return out.Bytes(), nil
}
