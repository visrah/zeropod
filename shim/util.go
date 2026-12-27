package shim

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/opencontainers/runtime-spec/specs-go"
)

const RuntimeName = "io.containerd.zeropod.v2"

func GetSpec(bundlePath string) (*specs.Spec, error) {
	var bundleSpec specs.Spec
	bundleConfigContents, err := os.ReadFile(filepath.Join(bundlePath, "config.json"))
	if err != nil {
		return nil, fmt.Errorf("failed to read budle: %w", err)
	}

	if err := json.Unmarshal(bundleConfigContents, &bundleSpec); err != nil {
		return nil, err
	}

	return &bundleSpec, nil
}

// GetNetworkNS reads the bundle's OCI spec and returns the network NS path of
// the container.
func GetNetworkNS(spec *specs.Spec) (string, error) {
	for _, ns := range spec.Linux.Namespaces {
		if ns.Type == specs.NetworkNamespace {
			return ns.Path, nil
		}
	}

	return "", fmt.Errorf("could not find network namespace in container spec")
}

// setBundleResources merges resources into linux.resources of the config.json
// of the bundle and returns the new spec. The document is edited generically
// so no field of it is lost. Device rules are left as they were.
func setBundleResources(bundle string, resources []byte) (*specs.Spec, error) {
	update, err := decodeObject(resources)
	if err != nil {
		return nil, fmt.Errorf("decoding resources: %w", err)
	}
	delete(update, "devices")

	path := filepath.Join(bundle, "config.json")
	orig, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	doc, err := decodeObject(orig)
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	linux, ok := doc["linux"].(map[string]any)
	if !ok {
		return nil, errors.New("config.json has no linux section")
	}
	current, ok := linux["resources"].(map[string]any)
	if !ok {
		current = map[string]any{}
		linux["resources"] = current
	}
	mergeObject(current, update)

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	spec := &specs.Spec{}
	if err := json.Unmarshal(out, spec); err != nil {
		return nil, err
	}
	return spec, writeFileAtomic(path, out)
}

// writeFileAtomic replaces the file at path. A partly written config.json
// would break every following restore.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func decodeObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func mergeObject(dst, src map[string]any) {
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			if old, ok := dst[k].(map[string]any); ok {
				mergeObject(old, sub)
				continue
			}
		}
		dst[k] = v
	}
}
