package kubernetes

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
)

type objectKey struct {
	apiVersion string
	kind       string
	namespace  string
	name       string
}

// equivalentApplyObjects compares the same named objects as kubectl would
// apply. A partial response, including a missing sibling, cannot hide drift.
func equivalentApplyObjects(live, projected string, ignore []string) bool {
	before := applyObjects(live)
	after := applyObjects(projected)
	if len(before) == 0 || len(before) != len(after) {
		return false
	}
	for key, current := range before {
		next, ok := after[key]
		if !ok {
			return false
		}
		for _, paths := range [][]string{kubeNoise, ignore} {
			for _, path := range paths {
				deleteAt(current, pointerParts(path))
				deleteAt(next, pointerParts(path))
			}
		}
		if !reflect.DeepEqual(current, next) {
			return false
		}
	}
	return true
}

// kubectl get emits a List for a batch. kubectl apply may emit successive
// objects. Index both forms so a change in response order has no effect.
func applyObjects(raw string) map[objectKey]map[string]any {
	objects := make(map[objectKey]map[string]any)
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	for {
		var entry map[string]any
		if err := dec.Decode(&entry); errors.Is(err, io.EOF) {
			return objects
		} else if err != nil {
			return nil
		}
		if entry["kind"] != "List" || entry["apiVersion"] != "v1" {
			if !addApplyObject(objects, entry) {
				return nil
			}
			continue
		}
		items, ok := entry["items"].([]any)
		if !ok {
			return nil
		}
		for _, item := range items {
			object, _ := item.(map[string]any)
			if !addApplyObject(objects, object) {
				return nil
			}
		}
	}
}

func addApplyObject(objects map[objectKey]map[string]any, object map[string]any) bool {
	meta, _ := object["metadata"].(map[string]any)
	version, _ := object["apiVersion"].(string)
	kind, _ := object["kind"].(string)
	namespace, _ := meta["namespace"].(string)
	name, _ := meta["name"].(string)
	key := objectKey{version, kind, namespace, name}
	if name == "" || version == "" || kind == "" || objects[key] != nil {
		return false
	}
	objects[key] = object
	return true
}
