package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// podAnnotationsUpToDate reports whether every annotation in want is listed in
// have. Extra entries someone added by hand do not count as out of date.
func podAnnotationsUpToDate(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// mergePodAnnotations returns want followed by the entries of have that are
// not in want, so hand-added entries survive an update.
func mergePodAnnotations(have, want []string) []string {
	merged := slices.Clone(want)
	for _, h := range have {
		if !slices.Contains(merged, h) {
			merged = append(merged, h)
		}
	}
	return merged
}

// updatePodAnnotations makes sure the pod_annotations list of the zeropod
// runtime table in the containerd config file at path contains all of want.
// Only that list is rewritten, everything else in the file (opt path,
// SystemdCgroup, comments, other runtimes) is kept byte for byte. It returns
// whether the file changed. The file is replaced atomically.
func updatePodAnnotations(path string, want []string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	lines := strings.Split(string(data), "\n")

	header := -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && !strings.HasPrefix(t, "[[") && strings.HasSuffix(t, "."+"runtimes.zeropod]") {
			header = i
			break
		}
	}
	if header < 0 {
		return false, fmt.Errorf("no zeropod runtime table found in %s", path)
	}

	// the table ends at the next table header
	tableEnd := len(lines)
	for i := header + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "[") {
			tableEnd = i
			break
		}
	}

	start, end := -1, -1
	for i := header + 1; i < tableEnd; i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "pod_annotations") {
			start = i
			end = i
			// the list may span several lines
			for j := i; j < tableEnd; j++ {
				if strings.Contains(lines[j], "]") {
					end = j
					break
				}
			}
			break
		}
	}

	var have []string
	indent := "  "
	if start >= 0 {
		block := strings.Join(lines[start:end+1], "\n")
		var parsed struct {
			PodAnnotations []string `toml:"pod_annotations"`
		}
		if err := toml.Unmarshal([]byte(block), &parsed); err != nil {
			return false, fmt.Errorf("parsing pod_annotations in %s: %w", path, err)
		}
		have = parsed.PodAnnotations
		indent = lines[start][:len(lines[start])-len(strings.TrimLeft(lines[start], " \t"))]
		if podAnnotationsUpToDate(have, want) {
			return false, nil
		}
	}

	list, err := annotationsTomlFor(mergePodAnnotations(have, want))
	if err != nil {
		return false, err
	}
	newBlock := strings.Split(indent+"pod_annotations = "+strings.TrimRight(list, "\n"), "\n")
	if start >= 0 {
		lines = slices.Concat(lines[:start], newBlock, lines[end+1:])
	} else {
		lines = slices.Concat(lines[:header+1], newBlock, lines[header+1:])
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck
	if _, err := tmp.WriteString(strings.Join(lines, "\n")); err != nil {
		tmp.Close() //nolint:errcheck
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Chmod(tmp.Name(), info.Mode()); err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, err
	}
	return true, nil
}
