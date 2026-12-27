package shim

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
)

const ioUringSetup = "io_uring_setup"

// DenyIOUring changes the seccomp profile in the bundle so that io_uring_setup
// fails with ENOSYS, as it does on a kernel without io_uring. CRIU can't
// checkpoint a process which uses io_uring, so MariaDB for example would never
// scale down. Applications fall back to other interfaces.
func DenyIOUring(bundle string) error {
	path := filepath.Join(bundle, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	doc, err := decodeObject(data)
	if err != nil {
		return err
	}
	linux, ok := doc["linux"].(map[string]any)
	if !ok {
		return errors.New("config.json has no linux section")
	}

	deny := map[string]any{
		"names":    []any{ioUringSetup},
		"action":   "SCMP_ACT_ERRNO",
		"errnoRet": 38, // ENOSYS
	}
	profile, ok := linux["seccomp"].(map[string]any)
	if !ok {
		// all of the node's architectures have to be listed, libseccomp kills
		// a process which makes a call for one that is missing.
		linux["seccomp"] = map[string]any{
			"defaultAction": "SCMP_ACT_ALLOW",
			"architectures": seccompArchitectures(runtime.GOARCH),
			"syscalls":      []any{deny},
		}
	} else {
		rules, _ := profile["syscalls"].([]any)
		kept := make([]any, 0, len(rules)+1)
		for _, r := range rules {
			rule, ok := r.(map[string]any)
			if !ok {
				kept = append(kept, r)
				continue
			}
			names, _ := rule["names"].([]any)
			rest := slices.DeleteFunc(slices.Clone(names), func(n any) bool { return n == ioUringSetup })
			if len(rest) == len(names) {
				kept = append(kept, rule)
				continue
			}
			if len(rest) > 0 {
				rule["names"] = rest
				kept = append(kept, rule)
			}
		}
		// with a default which denies, leaving the call out is enough
		if profile["defaultAction"] == "SCMP_ACT_ALLOW" || profile["defaultAction"] == "SCMP_ACT_LOG" {
			kept = append(kept, deny)
		}
		profile["syscalls"] = kept
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, out)
}

func seccompArchitectures(goarch string) []any {
	switch goarch {
	case "amd64":
		return []any{"SCMP_ARCH_X86_64", "SCMP_ARCH_X86", "SCMP_ARCH_X32"}
	case "arm64":
		return []any{"SCMP_ARCH_AARCH64", "SCMP_ARCH_ARM"}
	default:
		return []any{}
	}
}
