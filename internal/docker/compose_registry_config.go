package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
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
// value, so they can't disagree about which registry a request means. The
// other-case spellings of the host that newRegistryConfigDir also pins all
// normalize back to this one name.
func normalizeRegistryServer(server string) string {
	k := strings.ToLower(strings.TrimSpace(server))
	k = strings.TrimPrefix(k, "https://")
	k = strings.TrimPrefix(k, "http://")
	if host, _, ok := strings.Cut(k, "/"); ok {
		k = host
	}
	// Whitespace between the scheme and the host, or before the first slash,
	// is edge whitespace once the scheme and path are gone.
	k = strings.TrimSpace(k)
	if dockerHubAliases[k] {
		return "docker.io"
	}
	return k
}

// dockerHubAuthKeys are the keys a Docker Hub credential is copied under in
// the request's config once docker login has saved it. docker login stores
// only the legacy hub key, but Compose looks credentials up under the literal
// domain of the image reference, and the CLI maps only docker.io and
// index.docker.io onto the hub key. An image that names registry-1.docker.io
// would otherwise miss the request's login, and could land on the operator's
// helper.
var dockerHubAuthKeys = []string{"docker.io", "index.docker.io", "registry-1.docker.io", dockerHubConfigKey}

// detectDefaultCredsStore returns the credential store the Docker CLI would
// auto-select on this host for a config that names none: the platform's
// helper, when its docker-credential-* binary is on PATH, and empty otherwise.
// It mirrors the CLI's own detection (cli/config/credentials, DetectDefaultStore).
func detectDefaultCredsStore() string {
	var store string
	switch runtime.GOOS {
	case "darwin":
		store = "osxkeychain"
	case "windows":
		store = "wincred"
	case "linux":
		store = "secretservice"
		if _, err := exec.LookPath("pass"); err == nil {
			store = "pass"
		}
	default:
		return ""
	}
	if _, err := exec.LookPath("docker-credential-" + store); err != nil {
		return ""
	}
	return store
}

// registryConfigKeys lists the config keys a login for the normalized server
// can be stored or looked up under, so a credHelpers override covers each of
// them.
func registryConfigKeys(server string) []string {
	if server != "docker.io" {
		return []string{server, "https://" + server, "http://" + server}
	}
	keys := make([]string, 0, 3*len(dockerHubAliases)+1)
	for _, host := range []string{"docker.io", "index.docker.io", "registry-1.docker.io"} {
		keys = append(keys, host, "https://"+host, "http://"+host)
	}
	return append(keys, dockerHubConfigKey)
}

// maxRegistryHostSpellings caps how many other-case spellings of the supplied
// registry get their own keys in the request's config.
const maxRegistryHostSpellings = 32

// asciiLower returns a copy of b with only A-Z folded to a-z. It keeps the
// length and every offset, which bytes.ToLower does not: it folds non-ASCII
// too (the Kelvin sign becomes k) and can change byte lengths.
func asciiLower(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

// registryHostSpellings finds the other-case spellings of the supplied
// registry's host in texts. Docker looks a credential up under the exact host
// string an image names, so an image written as Reg.Example.COM misses the
// file-store pin and the saved login kept under reg.example.com. server is the
// normalized registry name; its targets are itself (it may carry a port) or,
// for docker.io, the three Hub hostnames. Every substring of a text that equals
// a target under ASCII case folding but isn't byte-equal to it is returned,
// deduplicated and sorted, at most maxRegistryHostSpellings of them.
//
// A server with a port is also searched by its host alone, and a mixed-case
// host found that way is paired with the port. That covers an image written
// ${HOST}:${PORT}/app, where the host and the port sit in different variables
// and no text holds the whole address. There are no word-boundary rules: each
// spelling folds to the supplied registry by construction, so an over-match
// only adds a key for the same registry to a private, request-scoped config.
// A host that Compose assembles from smaller pieces of the name itself isn't
// found.
func registryHostSpellings(server string, texts ...[]byte) []string {
	if server == "" {
		return nil
	}
	type target struct{ needle, suffix string }
	targets := []target{{server, ""}}
	if server == "docker.io" {
		targets = []target{{"docker.io", ""}, {"index.docker.io", ""}, {"registry-1.docker.io", ""}}
	} else if host, port, ok := splitRegistryPort(server); ok {
		targets = append(targets, target{host, ":" + port})
	}
	found := map[string]struct{}{}
	for _, text := range texts {
		lower := asciiLower(text)
		for _, t := range targets {
			needle := []byte(t.needle)
			for from := 0; from < len(lower); {
				i := bytes.Index(lower[from:], needle)
				if i < 0 {
					break
				}
				at := from + i
				if spelling := string(text[at : at+len(needle)]); spelling != t.needle {
					found[spelling+t.suffix] = struct{}{}
				}
				from = at + 1
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	out := make([]string, 0, len(found))
	for spelling := range found {
		out = append(out, spelling)
	}
	sort.Strings(out)
	if len(out) > maxRegistryHostSpellings {
		slog.Warn("registry host spellings truncated; the rest keep the operator's credential lookup",
			"found", len(out), "kept", maxRegistryHostSpellings)
		out = out[:maxRegistryHostSpellings]
	}
	return out
}

// splitRegistryPort splits a normalized registry name that carries a numeric
// port into its host and port.
func splitRegistryPort(server string) (host, port string, ok bool) {
	i := strings.LastIndexByte(server, ':')
	if i <= 0 || i == len(server)-1 {
		return "", "", false
	}
	for _, c := range server[i+1:] {
		if c < '0' || c > '9' {
			return "", "", false
		}
	}
	return server[:i], server[i+1:], true
}

// stackRegistryTexts reads the files a Compose run for the request can take an
// image host from: the first base and first override compose file Compose
// would pick, .env.drydock and .env, and every file the request sent, read
// back from disk so Dockerfiles and included fragments count. It is best
// effort: a missing or unreadable file contributes nothing and never fails the
// request, since Compose reports real file problems itself. The caller holds
// the stack lock.
func (cm *ComposeManager) stackRegistryTexts(req ComposeRequest) [][]byte {
	root, err := os.OpenRoot(cm.stacksDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	stackDir := effectiveStackDir(req)
	seen := map[string]bool{}
	var texts [][]byte
	read := func(name string) bool {
		rel, err := cm.rootedPath(stackDir, name)
		if err != nil || seen[rel] {
			return false
		}
		seen[rel] = true
		data, err := readRootedFile(root, rel)
		if err != nil {
			return false
		}
		texts = append(texts, data)
		return true
	}
	for _, names := range [][]string{composeBaseFiles, composeOverrideFiles} {
		for _, name := range names {
			// The first file that exists is the one Compose loads.
			if read(name) {
				break
			}
		}
	}
	read(".env.drydock")
	read(".env")
	files := make([]string, 0, len(req.Files))
	for name := range req.Files {
		files = append(files, name)
	}
	sort.Strings(files)
	for _, name := range files {
		read(name)
	}
	return texts
}

// operatorConfig is the operator's Docker config with its credential fields
// pulled out of the passthrough. The Docker CLI decodes config.json with
// encoding/json into a struct, which matches field names case-insensitively
// and merges repeated map fields, so `credhelpers` or `Auths` are credential
// fields to it. They are decoded the same way here, so no spelling of one can
// slip past the filtering and sit beside the canonical field Portwing writes.
type operatorConfig struct {
	// passthrough holds every other field, kept verbatim.
	passthrough map[string]json.RawMessage
	auths       map[string]json.RawMessage
	credHelpers map[string]string
	credsStore  string
}

func newOperatorConfig() operatorConfig {
	return operatorConfig{
		passthrough: map[string]json.RawMessage{},
		auths:       map[string]json.RawMessage{},
		credHelpers: map[string]string{},
	}
}

// parseOperatorConfig decodes a Docker config.json. Variants of auths and
// credHelpers are merged, later entries winning like Docker's decoder, and a
// later non-null credsStore replaces an earlier one.
func parseOperatorConfig(raw []byte) (operatorConfig, error) {
	op := newOperatorConfig()
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return op, fmt.Errorf("parsing docker config: %w", err)
	}
	if tok == nil {
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return op, fmt.Errorf("parsing docker config: unexpected data after null")
		}
		return op, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return op, fmt.Errorf("parsing docker config: expected a JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return op, fmt.Errorf("parsing docker config: %w", err)
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return op, fmt.Errorf("parsing docker config: %w", err)
		}
		switch {
		case strings.EqualFold(key, "auths"):
			if err := json.Unmarshal(value, &op.auths); err != nil {
				return op, fmt.Errorf("parsing docker config auths: %w", err)
			}
		case strings.EqualFold(key, "credHelpers"):
			if err := json.Unmarshal(value, &op.credHelpers); err != nil {
				return op, fmt.Errorf("parsing docker config credHelpers: %w", err)
			}
		case strings.EqualFold(key, "credsStore"):
			if err := json.Unmarshal(value, &op.credsStore); err != nil {
				return op, fmt.Errorf("parsing docker config credsStore: %w", err)
			}
		default:
			op.passthrough[key] = value
		}
	}
	if _, err := dec.Token(); err != nil {
		return op, fmt.Errorf("parsing docker config: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return op, fmt.Errorf("parsing docker config: unexpected data after the JSON object")
	}
	// A JSON null decodes to a nil map, which the override assigned later
	// would panic on.
	if op.auths == nil {
		op.auths = map[string]json.RawMessage{}
	}
	if op.credHelpers == nil {
		op.credHelpers = map[string]string{}
	}
	return op, nil
}

// marshal renders the config with the credential fields written back under
// their canonical names. credHelpers is always written, credsStore only when
// set.
// marshal encodes the config. Every RawMessage in it came out of a JSON
// decoder (parseOperatorConfig, or an entry docker login saved and that was
// parsed back), so encoding can't fail; a failure means that invariant broke,
// and marshal panics rather than write a truncated config.
func (op operatorConfig) marshal() []byte {
	cfg := make(map[string]json.RawMessage, len(op.passthrough)+3)
	for k, v := range op.passthrough {
		cfg[k] = v
	}
	// encoding/json can't fail on a map[string]string or a string: every
	// string encodes (invalid UTF-8 is replaced), so these errors are dropped.
	rawHelpers, _ := json.Marshal(op.credHelpers)
	cfg["credHelpers"] = rawHelpers
	if op.credsStore != "" {
		rawStore, _ := json.Marshal(op.credsStore)
		cfg["credsStore"] = rawStore
	}
	cfg["auths"] = mustMarshalDecoded(op.auths)
	return mustMarshalDecoded(cfg)
}

func mustMarshalDecoded(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("docker config holds a value that did not come from a JSON decoder: " + err.Error())
	}
	return b
}

// operatorDockerConfigDir returns the directory the Docker CLI reads its
// config from in the agent's own environment.
//
// The result is always absolute, so the config the agent inspects is the one
// Compose reads: a relative DOCKER_CONFIG is taken against the agent's working
// directory (buildEnv passes the absolute value on, because a Compose started
// in the stack directory would otherwise resolve it there), and with HOME unset
// the account's home from the user database is used, as Docker does. It is ""
// when neither can be found.
func operatorDockerConfigDir() string {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return ""
		}
		return abs
	}
	if home := accountHomeDir(); home != "" {
		return filepath.Join(home, ".docker")
	}
	return ""
}

// Seams for tests.
var (
	userHomeDir = os.UserHomeDir
	currentUser = user.Current
)

// accountHomeDir returns $HOME, or the home directory the user database lists
// for the agent's uid when HOME is unset.
func accountHomeDir() string {
	if home, err := userHomeDir(); err == nil && filepath.IsAbs(home) {
		return home
	}
	if u, err := currentUser(); err == nil && filepath.IsAbs(u.HomeDir) {
		return u.HomeDir
	}
	return ""
}

// newRegistryConfigDir creates a private, request-scoped Docker config
// directory for a request that supplies registry credentials. Its config.json
// is a copy of the operator's config with the credential state replaced: the
// operator's credsStore is kept (or, with none, the host's default helper the
// CLI would have auto-selected) and so are the credHelpers and auths for every
// other registry, but entries for the registry the request supplied are
// dropped (credentials for Docker Hub are fanned out across its alias keys
// after the login, see copyRegistryLogin), and the file store is forced for
// that registry (whether or not the operator has a credsStore) so the request's
// login lands in this directory's config.json rather than a shared store.
// Docker looks credentials up under the exact host string an image names, so
// hostSpellings, other-case spellings of the supplied host found in the
// request's files (see registryHostSpellings), get the same pin. A spelling
// that doesn't normalize to the supplied registry is ignored, so every extra
// key still names the one registry. The operator's own config is only read,
// never written.
//
// scratchRoot is the verified private scratch root the directory is created in
// (see verifiedScratchRoot). The caller must call the returned cleanup on every
// exit path.
func newRegistryConfigDir(scratchRoot, operatorDir, rawServer string, hostSpellings ...string) (dir string, cleanup func(), err error) {
	op := newOperatorConfig()
	if operatorDir != "" {
		// The bounded, nonblocking reader: a FIFO at the path can't hang the
		// read and a huge file can't exhaust memory.
		raw, readErr := readDockerConfigFile(operatorDir)
		if readErr == nil {
			parsed, parseErr := parseOperatorConfig(raw)
			if parseErr != nil {
				return "", nil, parseErr
			}
			op = parsed
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return "", nil, fmt.Errorf("reading docker config: %w", readErr)
		}
	}

	supplied := normalizeRegistryServer(rawServer)
	helpers, auths := op.credHelpers, op.auths

	// The CLI auto-selects a platform helper only for a config with no
	// credential state at all. The copy always carries a credHelpers override,
	// which would switch that off for every other registry, so the choice the
	// CLI would have made for the operator's config is written down instead.
	if op.credsStore == "" && len(helpers) == 0 && len(auths) == 0 {
		op.credsStore = detectDefaultCredsStore()
	}

	for key := range helpers {
		if normalizeRegistryServer(key) == supplied {
			delete(helpers, key)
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
	for _, spelling := range hostSpellings {
		if normalizeRegistryServer(spelling) != supplied {
			continue
		}
		helpers[spelling] = ""
		helpers["https://"+spelling] = ""
		helpers["http://"+spelling] = ""
	}

	op.credHelpers, op.auths = helpers, auths
	body := op.marshal()

	// MkdirTemp creates the directory 0700, inside the verified scratch root.
	dir, err = os.MkdirTemp(scratchRoot, "portwing-docker-config-")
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

// copyRegistryLogin copies the entry docker login saved for server in the
// request's config to every other key a lookup can use: the Docker Hub alias
// keys for docker.io, plus each other-case spelling in hostSpellings. It copies
// what Docker stored, not what the request carried: the login strips a trailing
// line ending from the password and can save an identity credential in place
// of it, so an entry built from the raw request could pass the login and still
// fail the pull. The entry is copied verbatim and never logged. A login that
// saved no entry leaves the config as it is.
func copyRegistryLogin(dir, server string, hostSpellings []string) error {
	path := filepath.Join(dir, "config.json")
	raw, err := os.ReadFile(path) // #nosec G304 -- request-scoped config path created by newRegistryConfigDir.
	if err != nil {
		return fmt.Errorf("reading request docker config: %w", err)
	}
	op, err := parseOperatorConfig(raw)
	if err != nil {
		return err
	}
	saveKey := server
	if server == "docker.io" {
		saveKey = dockerHubConfigKey
	}
	entry, ok := op.auths[saveKey]
	if !ok {
		for key, v := range op.auths {
			if normalizeRegistryServer(key) == server {
				entry, ok = v, true
				break
			}
		}
	}
	if !ok {
		// Nothing was saved, so there is nothing to copy.
		return nil
	}
	var keys []string
	if server == "docker.io" {
		keys = append(keys, dockerHubAuthKeys...)
	}
	for _, spelling := range hostSpellings {
		if normalizeRegistryServer(spelling) == server {
			keys = append(keys, spelling)
		}
	}
	for _, key := range keys {
		op.auths[key] = append(json.RawMessage(nil), entry...)
	}
	body := op.marshal()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return fmt.Errorf("writing request docker config: %w", err)
	}
	return nil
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
// and reports whether anything is left worth keeping. The value is decoded the
// way the operator's config file is, so a differently spelled auths field is
// merged and filtered like the canonical one.
func filterAuthConfig(value, supplied string) (string, bool) {
	op, err := parseOperatorConfig([]byte(value))
	if err != nil {
		return "", false
	}
	for key := range op.auths {
		if normalizeRegistryServer(key) == supplied {
			delete(op.auths, key)
		}
	}
	if len(op.auths) == 0 {
		return "", false
	}
	body := op.marshal()
	return string(body), true
}
