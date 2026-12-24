package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/remotes/docker"
)

// registryAuthFile is where the optional pull secret of the node daemonset is
// mounted. The CRIU image is pulled with containerd directly, so neither the
// pull secrets of pods nor the registry config of the CRI apply to it.
const registryAuthFile = "/etc/zeropod-registry/.dockerconfigjson"

type registryCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Auth     string `json:"auth"`
}

// loadRegistryCredentials reads a dockerconfigjson file into credentials by
// registry host. A missing file is no error, the pull is anonymous then.
func loadRegistryCredentials(path string) (map[string]registryCredentials, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config struct {
		Auths map[string]registryCredentials `json:"auths"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	hosts := map[string]registryCredentials{}
	for key, creds := range config.Auths {
		if creds.Username == "" && creds.Auth != "" {
			decoded, err := base64.StdEncoding.DecodeString(creds.Auth)
			if err != nil {
				return nil, fmt.Errorf("decoding the credentials of %s: %w", key, err)
			}
			creds.Username, creds.Password, _ = strings.Cut(string(decoded), ":")
		}
		// keys can be hosts or URLs
		host := strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://")
		host, _, _ = strings.Cut(host, "/")
		hosts[host] = creds
	}
	return hosts, nil
}

// pullOpts returns the options to pull with the credentials of the file, if
// there is one.
func pullOpts(path string) ([]containerd.RemoteOpt, error) {
	hosts, err := loadRegistryCredentials(path)
	if err != nil || len(hosts) == 0 {
		return nil, err
	}
	authorizer := docker.NewDockerAuthorizer(docker.WithAuthCreds(func(host string) (string, string, error) {
		creds := hosts[host]
		return creds.Username, creds.Password, nil
	}))
	return []containerd.RemoteOpt{containerd.WithResolver(docker.NewResolver(docker.ResolverOptions{
		Hosts: docker.ConfigureDefaultRegistries(docker.WithAuthorizer(authorizer)),
	}))}, nil
}
