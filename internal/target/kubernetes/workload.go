package kubernetes

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// SelectDeployment returns, normalised, the one apps/v1 Deployment in a
// reviewed workload file that a binding names by namespace and resource
// (ADR-0012). Other documents in the file are not part of the workload.
//
// Normalising decodes and re-encodes the document without comments, so the
// same Deployment always gives the same bytes and review comments are not
// stored with the environment. Aliases and merge keys are refused: they could
// make the stored manifest differ from what a reviewer read.
func SelectDeployment(file []byte, namespace, resource string) (string, error) {
	dec := yaml.NewDecoder(bytes.NewReader(file))
	var selected *yaml.Node
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", fmt.Errorf("expected the workload file as valid YAML: %w", decodeError(err))
		}
		var head struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string
			Metadata   struct{ Name, Namespace string }
		}
		if doc.Decode(&head) != nil || head.APIVersion != "apps/v1" || head.Kind != "Deployment" ||
			head.Metadata.Namespace != namespace || "deployment/"+head.Metadata.Name != resource {
			continue
		}
		if selected != nil {
			return "", fmt.Errorf("the workload file holds more than one apps/v1 Deployment %s in namespace %s", resource, namespace)
		}
		selected = &doc
	}
	if selected == nil {
		return "", fmt.Errorf("the workload file holds no apps/v1 Deployment %s in namespace %s", resource, namespace)
	}
	if err := stripReviewNotes(selected); err != nil {
		return "", err
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(selected); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return out.String(), nil
}

func stripReviewNotes(node *yaml.Node) error {
	if node.Kind == yaml.AliasNode || node.Anchor != "" || node.Tag == "!!merge" {
		return errors.New("the workload Deployment must not use YAML aliases, anchors or merge keys")
	}
	node.HeadComment, node.LineComment, node.FootComment = "", "", ""
	for _, child := range node.Content {
		if err := stripReviewNotes(child); err != nil {
			return err
		}
	}
	return nil
}
