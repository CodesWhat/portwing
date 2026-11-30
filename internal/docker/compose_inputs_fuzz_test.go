// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

var composeInputsProjectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// FuzzComposeStackInputs feeds the untrusted values a compose request turns
// into files and flags through the parsers that consume them, none of which
// the request-validation target reaches: the stack's compose YAML, the .env
// rendering of an env var, the derived project name, the file mode and the
// registry server. None may panic, and each result is held to the property the
// caller relies on: an env value Compose's own dotenv parser reads back byte
// for byte, a project name that is always a legal Compose project name, a mode
// that never carries bits past the mask, and a registry server that is https,
// host-only and free of user info.
func FuzzComposeStackInputs(f *testing.F) {
	f.Add([]byte("name: web\nservices:\n  app:\n    image: nginx\n"), "KEY", "value", "stacks/web", `"0755"`, "registry.example.com")
	f.Add([]byte("services: {}\n"), "A_B1", `it's a \ test $X`, "a/b-c", `493`, "https://ghcr.io:443")
	f.Add([]byte("name: [unterminated\n"), "1BAD", "line\nbreak", "../up", `"9"`, "http://insecure.example")
	f.Add([]byte("- not\n- a mapping\n"), "", "", "", `{}`, "-flag")
	f.Add([]byte("name: &a x\nother: *a\n"), "K", `trailing\`, ".", `null`, "user:pw@host")
	f.Add([]byte("name: \"  spaced  \"\n"), "K", "$VAR ${X:-d} #c", "Z/Y", `"0o755"`, "host:99999")
	f.Add([]byte(""), "k", "'", "A B/C", `4294967296`, "https://host/path?q#f")

	f.Fuzz(func(t *testing.T, yamlData []byte, key, value, stackDir, rawMode, server string) {
		name, err := composeFileName(yamlData)
		if err == nil && name != strings.TrimSpace(name) {
			t.Fatalf("composeFileName returned untrimmed %q", name)
		}

		rendered, err := renderEnvFile(map[string]string{key: value, "NEIGHBOR": "x"})
		if err == nil {
			// The same lookup the Compose side uses: anything that survives
			// interpolation shows up as a changed value.
			got, parseErr := dotenv.UnmarshalBytesWithLookup(rendered, func(string) (string, bool) { return "LOOKED_UP", true })
			if parseErr != nil {
				t.Fatalf("compose dotenv rejected the rendered file: %v\n%s", parseErr, rendered)
			}
			if got[key] != value {
				t.Fatalf("env var %q = %q after a round trip, want %q\nfile: %s", key, got[key], value, rendered)
			}
			if got["NEIGHBOR"] != "x" && key != "NEIGHBOR" {
				t.Fatalf("a value swallowed its neighbor: NEIGHBOR = %q\nfile: %s", got["NEIGHBOR"], rendered)
			}
		}

		project := deriveProjectName(stackDir)
		if !composeInputsProjectName.MatchString(project) {
			t.Fatalf("deriveProjectName(%q) = %q, not a legal Compose project name", stackDir, project)
		}
		if again := deriveProjectName(stackDir); again != project {
			t.Fatalf("deriveProjectName(%q) is not deterministic: %q then %q", stackDir, project, again)
		}
		_ = legacyProjectName(stackDir)

		if mode, err := parseStackFileMode(json.RawMessage(rawMode)); err == nil {
			masked := maskStackFileMode(mode)
			if masked&^os.FileMode(0o755|0o600) != 0 {
				t.Fatalf("maskStackFileMode(%o) = %o carries bits past the mask", mode, masked)
			}
			if masked&0o600 != 0o600 {
				t.Fatalf("maskStackFileMode(%o) = %o dropped the owner read/write bits", mode, masked)
			}
		}

		if err := validateRegistryServer(server); err == nil {
			if server == "" || strings.HasPrefix(server, "-") {
				t.Fatalf("validateRegistryServer accepted %q", server)
			}
			if strings.ContainsAny(server, "@?#") {
				t.Fatalf("validateRegistryServer accepted %q, which carries user info, a query or a fragment", server)
			}
			if i := strings.Index(server, "://"); i >= 0 && !strings.EqualFold(server[:i], "https") {
				t.Fatalf("validateRegistryServer accepted non-https server %q", server)
			}
		}
	})
}
