package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadRegistryCredentials(t *testing.T) {
	hosts, err := loadRegistryCredentials(filepath.Join(t.TempDir(), "missing"))
	require.NoError(t, err)
	assert.Empty(t, hosts)

	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"auths":{
		"ghcr.io":{"auth":"dXNlcjp0b2s6ZW4="},
		"https://registry.example.com/v1/":{"username":"a","password":"b"}}}`), 0o600))
	hosts, err = loadRegistryCredentials(path)
	require.NoError(t, err)
	assert.Equal(t, "user", hosts["ghcr.io"].Username)
	assert.Equal(t, "tok:en", hosts["ghcr.io"].Password, "only the first colon separates")
	assert.Equal(t, "a", hosts["registry.example.com"].Username)

	require.NoError(t, os.WriteFile(path, []byte(`{`), 0o600))
	_, err = loadRegistryCredentials(path)
	assert.Error(t, err)
}
