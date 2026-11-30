package docker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// dockerHubAliases are the names a Docker Hub login can arrive under. They all
// name one registry, so a request that supplies any of them replaces the
// operator's entry for every other.
var dockerHubAliases = map[string]bool{
	"docker.io":            true,
	"index.docker.io":      true,
	"registry-1.docker.io": true,
}

// dockerHubConfigKey is the key the Docker CLI uses for Docker Hub.
const dockerHubConfigKey = "https://index.docker.io/v1/"

// normalizeRegistryServer reduces a registry server or Docker config key to
// the value everything else derives from: lowercased, with the scheme and
// anything from the first slash on removed the way docker login does, and
// every Docker Hub alias folded to docker.io. The login argument, the override
// keys and the keys removed from the operator's config all come from this one
// value, so they can't disagree about which registry a request means.
func normalizeRegistryServer(server string) string {
	k := strings.ToLower(strings.TrimSpace(server))
	k = strings.TrimPrefix(k, "https://")
	k = strings.TrimPrefix(k, "http://")
	if host, _, ok := strings.Cut(k, "/"); ok {
		k = host
	}
	if dockerHubAliases[k] {
		return "docker.io"
	}
	return k
}

// registryConfigKeys lists the config keys a login for the normalized server
// can be stored or looked up under, so a credHelpers override covers each of
// them.
func registryConfigKeys(server string) []string {
	keys := []string{server, "https://" + server, "http://" + server}
	if server == "docker.io" {
		keys = append(keys, dockerHubConfigKey)
	}
	return keys
}

// operatorDockerConfigDir returns the directory the Docker CLI reads its
// config from in the agent's own environment.
func operatorDockerConfigDir() string {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".docker")
	}
	return ""
}

// newRegistryConfigDir creates a private, request-scoped Docker config
// directory for a request that supplies registry credentials. Its config.json
// is a copy of the operator's config with the credential state replaced: the
// operator's credsStore is kept and so are the credHelpers and auths for every
// other registry, but entries for the registry the request supplied are
// dropped, and the file store is forced for that registry (whether or not the
// operator has a credsStore) so the request's login lands in this directory's
// config.json rather than a shared store. The
// operator's own config is only read, never written.
//
// The caller must call the returned cleanup on every exit path.
func newRegistryConfigDir(operatorDir, rawServer string) (dir string, cleanup func(), err error) {
	cfg := map[string]json.RawMessage{}
	if operatorDir != "" {
		raw, readErr := os.ReadFile(filepath.Join(operatorDir, "config.json")) // #nosec G304 -- operator-controlled Docker config path.
		switch {
		case readErr == nil:
			if jsonErr := json.Unmarshal(raw, &cfg); jsonErr != nil {
				return "", nil, fmt.Errorf("parsing docker config: %w", jsonErr)
			}
			if cfg == nil {
				cfg = map[string]json.RawMessage{}
			}
		case !errors.Is(readErr, os.ErrNotExist):
			return "", nil, fmt.Errorf("reading docker config: %w", readErr)
		}
	}

	supplied := normalizeRegistryServer(rawServer)

	helpers := map[string]string{}
	if raw, ok := cfg["credHelpers"]; ok {
		if err := json.Unmarshal(raw, &helpers); err != nil {
			return "", nil, fmt.Errorf("parsing docker config credHelpers: %w", err)
		}
		// A JSON null decodes to a nil map, which the override below would
		// panic assigning to.
		if helpers == nil {
			helpers = map[string]string{}
		}
	}
	for key := range helpers {
		if normalizeRegistryServer(key) == supplied {
			delete(helpers, key)
		}
	}

	auths := map[string]json.RawMessage{}
	if raw, ok := cfg["auths"]; ok {
		if err := json.Unmarshal(raw, &auths); err != nil {
			return "", nil, fmt.Errorf("parsing docker config auths: %w", err)
		}
	}
	for key := range auths {
		if normalizeRegistryServer(key) == supplied {
			delete(auths, key)
		}
	}

	// An empty helper name makes the CLI use the file store for that registry
	// even when a credsStore is set. Without it the credsStore would win over
	// the login written to this directory's config.json. It is installed even
	// when the operator has no credsStore or helpers: a config with nothing to
	// say about credentials lets the CLI auto-select a host helper (the
	// keychain, a desktop store) and the request login would land in it,
	// outliving the request.
	for _, key := range registryConfigKeys(supplied) {
		helpers[key] = ""
	}

	rawHelpers, err := json.Marshal(helpers)
	if err != nil {
		return "", nil, err
	}
	cfg["credHelpers"] = rawHelpers
	rawAuths, err := json.Marshal(auths)
	if err != nil {
		return "", nil, err
	}
	cfg["auths"] = rawAuths

	body, err := json.Marshal(cfg)
	if err != nil {
		return "", nil, err
	}

	// MkdirTemp creates the directory 0700.
	dir, err = os.MkdirTemp("", "portwing-docker-config-")
	if err != nil {
		return "", nil, fmt.Errorf("creating request docker config: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(dir) }

	if err := os.WriteFile(filepath.Join(dir, "config.json"), body, 0o600); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("writing request docker config: %w", err)
	}

	// The CLI looks for plugins (docker compose among them) under its config
	// directory first, so keep an operator-provisioned plugin directory visible.
	if operatorDir != "" {
		plugins := filepath.Join(operatorDir, "cli-plugins")
		if abs, absErr := filepath.Abs(plugins); absErr == nil {
			if _, statErr := os.Stat(abs); statErr == nil {
				if err := os.Symlink(abs, filepath.Join(dir, "cli-plugins")); err != nil {
					cleanup()
					return "", nil, fmt.Errorf("linking docker cli-plugins: %w", err)
				}
			}
		}
	}

	return dir, cleanup, nil
}

// withDockerConfig returns env with DOCKER_CONFIG set to dir, replacing any
// existing entry.
func withDockerConfig(env []string, dir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, "DOCKER_CONFIG=") {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "DOCKER_CONFIG="+dir)
}

// withoutRegistryAuthConfig returns env with the registry named by server (and
// every alias of it) removed from DOCKER_AUTH_CONFIG, so the operator's
// environment can't supply credentials for the registry the request logged in
// to. Entries for other registries are kept. When no registry is left, or the
// value isn't a Docker config object the CLI could read either, the variable
// is dropped. server is normalized here, so a raw or normalized value both work.
func withoutRegistryAuthConfig(env []string, server string) []string {
	const prefix = "DOCKER_AUTH_CONFIG="
	supplied := normalizeRegistryServer(server)
	out := make([]string, 0, len(env))
	for _, entry := range env {
		value, ok := strings.CutPrefix(entry, prefix)
		if !ok {
			out = append(out, entry)
			continue
		}
		if filtered, keep := filterAuthConfig(value, supplied); keep {
			out = append(out, prefix+filtered)
		}
	}
	return out
}

// filterAuthConfig drops the supplied registry from a DOCKER_AUTH_CONFIG value
// and reports whether anything is left worth keeping.
func filterAuthConfig(value, supplied string) (string, bool) {
	cfg := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(value), &cfg); err != nil || cfg == nil {
		return "", false
	}
	auths := map[string]json.RawMessage{}
	if raw, ok := cfg["auths"]; ok {
		if err := json.Unmarshal(raw, &auths); err != nil {
			return "", false
		}
	}
	for key := range auths {
		if normalizeRegistryServer(key) == supplied {
			delete(auths, key)
		}
	}
	if len(auths) == 0 {
		return "", false
	}
	rawAuths, err := json.Marshal(auths)
	if err != nil {
		return "", false
	}
	cfg["auths"] = rawAuths
	body, err := json.Marshal(cfg)
	if err != nil {
		return "", false
	}
	return string(body), true
}
