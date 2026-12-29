package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The CRIU image is referenced from the installer, the manager image build,
// the kustomize overlay, the Makefile and the workflows. They must all name
// the same tag, otherwise a node can end up with a CRIU build that does not
// contain our patches.
func TestCRIUImageTagConsistent(t *testing.T) {
	want := *criuImage
	const prefix = "docker.io/ravishdussaruth/zeropod-criu:"
	require.Contains(t, want, prefix, "the installer default must be our own image")
	tag := want[len(prefix):]

	find := func(file, pattern string) string {
		b, err := os.ReadFile(file)
		require.NoError(t, err, file)
		m := regexp.MustCompile(pattern).FindSubmatch(b)
		require.NotNil(t, m, "%s: no match for %s", file, pattern)
		return string(m[1])
	}

	assert.Equal(t, want, find("../manager/Dockerfile", `ARG CRIU_IMAGE=(\S+)`))
	assert.Equal(t, want, find("../../config/production/kustomization.yaml", `-criu-image=(\S+)`))
	assert.Equal(t, tag, find("../../Makefile", `CRIU_TAG := (\S+)`))
	for _, wf := range []string{"build_push.yml", "build_push_commit.yml", "build_push_criu.yml"} {
		assert.Equal(t, tag, find("../../.github/workflows/"+wf, `CRIU_TAG: (\S+)`), wf)
	}
}
