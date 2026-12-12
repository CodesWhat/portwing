// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/template"
	"go.yaml.in/yaml/v4"
)

const (
	// guardMaxDepth and guardMaxFiles bound how far the guard follows
	// include and extends links between in-directory files.
	guardMaxDepth = 8
	guardMaxFiles = 64
)

// composeInputError is the refusal the compose input guard returns. Execute
// reports it the way it reports any other validation failure: success=false
// with the message in the response, before any Compose process starts.
type composeInputError struct{ msg string }

func (e *composeInputError) Error() string { return e.msg }

// guardComposeInputs refuses a stack whose Compose files reference anything
// outside the stack directory, before any Compose process starts.
//
// Compose reads every file a project references with the agent's own
// filesystem access, so those reads never pass through the Docker API policy.
// A stack could otherwise pull agent-local files into a container (an
// env_file under the agent's credentials directory) or hand the daemon the
// agent's filesystem (build.context "/"). The checked references are include
// (path, project_directory, env_file; remote includes are refused outright),
// extends.file, env_file, label_file, build.context, a local build.dockerfile,
// local build.additional_contexts, top-level secrets and configs files, and
// COMPOSE_FILE and COMPOSE_ENV_FILES from the stack's env. A service with a
// provider key is refused too. Values are checked after variable
// interpolation, with the symlinks of the existing part of the path resolved.
//
// Deliberately not checked: bind mount sources (they reach the daemon through
// the Docker API, where Sockguard's policy applies), remote build contexts
// (the daemon fetches those, not the agent), and image-only services.
//
// Every operation loads the project, so every operation is guarded. A file
// that doesn't parse is left for Compose to report.
func (cm *ComposeManager) guardComposeInputs(req ComposeRequest) error {
	stackAbs, err := cm.resolveStackRoot(effectiveStackDir(req))
	if err != nil {
		return nil // validateRequest already refused the path
	}
	rootReal := evalSymlinksOrSelf(stackAbs)
	if info, err := os.Stat(rootReal); err != nil || !info.IsDir() {
		return nil
	}
	root, err := os.OpenRoot(rootReal)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	g := &composeGuard{rootReal: rootReal, root: root, visited: map[string]bool{}}
	g.env = g.loadEnv(req, cm.buildEnv())

	var files []string
	if cf := g.env["COMPOSE_FILE"]; cf != "" {
		sep := g.env["COMPOSE_PATH_SEPARATOR"]
		if sep == "" {
			sep = string(os.PathListSeparator)
		}
		for _, f := range strings.Split(cf, sep) {
			if f == "" {
				continue
			}
			if err := g.check("COMPOSE_FILE", "", f, []string{rootReal}); err != nil {
				return err
			}
			files = append(files, f)
		}
	}
	if ef := g.env["COMPOSE_ENV_FILES"]; ef != "" {
		for _, f := range strings.Split(ef, ",") {
			if err := g.check("COMPOSE_ENV_FILES", "", strings.TrimSpace(f), []string{rootReal}); err != nil {
				return err
			}
		}
	}
	if len(files) == 0 {
		for _, group := range [][]string{composeBaseFiles, composeOverrideFiles} {
			for _, name := range group {
				if _, err := g.root.Stat(name); err == nil {
					files = append(files, name)
					break
				}
			}
		}
	}
	for _, f := range files {
		abs, outside := g.resolve([]string{rootReal}, f)
		if outside {
			continue // already refused above
		}
		if err := g.walkFile(abs, []string{rootReal}, 0); err != nil {
			return err
		}
	}
	return nil
}

type composeGuard struct {
	rootReal string
	root     *os.Root
	env      map[string]string
	visited  map[string]bool
}

// loadEnv builds the variables Compose interpolates with: the subprocess
// environment over the env file it would read (.env.drydock when present and
// not cleared, else the project's .env).
func (g *composeGuard) loadEnv(req ComposeRequest, procEnv []string) map[string]string {
	env := map[string]string{}
	name := ".env"
	if !req.ClearEnvFile {
		if info, err := g.root.Stat(".env.drydock"); err == nil && info.Mode().IsRegular() {
			name = ".env.drydock"
		}
	}
	proc := map[string]string{}
	for _, entry := range procEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			proc[k] = v
		}
	}
	if data, err := readRootedFile(g.root, name); err == nil {
		lookup := func(k string) (string, bool) { v, ok := proc[k]; return v, ok }
		if parsed, err := dotenv.UnmarshalBytesWithLookup(data, lookup); err == nil {
			for k, v := range parsed {
				env[k] = v
			}
		}
	}
	for k, v := range proc {
		env[k] = v
	}
	return env
}

func (g *composeGuard) interpolate(raw string) (string, bool) {
	out, err := template.Substitute(raw, func(k string) (string, bool) {
		v, ok := g.env[k]
		return v, ok
	})
	if err != nil {
		return "", false // an unresolvable value is Compose's to report
	}
	return out, true
}

// resolve returns the absolute, symlink-resolved path v names relative to each
// base. The first base that lands outside the root wins. The returned path is
// from the first base.
func (g *composeGuard) resolve(bases []string, v string) (string, bool) {
	first := ""
	for i, base := range bases {
		p := v
		if strings.HasPrefix(v, "~") {
			return v, true
		}
		if !filepath.IsAbs(v) {
			p = base + string(os.PathSeparator) + v
		}
		resolved := resolveThroughSymlinks(p)
		if !pathWithin(g.rootReal, resolved) {
			return resolved, true
		}
		if i == 0 {
			first = resolved
		}
	}
	return first, false
}

// resolveThroughSymlinks resolves symlinks in the part of p that exists and
// appends the rest lexically, so a not-yet-created path still resolves
// through an in-directory symlink to its real parent.
func resolveThroughSymlinks(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	var tail []string
	cur := p
	for {
		dir, base := filepath.Dir(cur), filepath.Base(cur)
		if dir == cur {
			return filepath.Clean(p)
		}
		tail = append([]string{base}, tail...)
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
		cur = dir
	}
}

func isRemoteRef(v string) bool {
	return strings.Contains(v, "://") || strings.HasPrefix(v, "git@")
}

func refusal(key, service string) error {
	if service == "" {
		return &composeInputError{msg: fmt.Sprintf("refusing compose input: %s references a path outside the stack directory", key)}
	}
	return &composeInputError{msg: fmt.Sprintf("refusing compose input: %s of service %q references a path outside the stack directory", key, service)}
}

// check interpolates v and refuses it when it resolves outside the root.
func (g *composeGuard) check(key, service, raw string, bases []string) error {
	v, ok := g.interpolate(raw)
	if !ok || v == "" {
		return nil
	}
	if _, outside := g.resolve(bases, v); outside {
		return refusal(key, service)
	}
	return nil
}

// walkFile checks one Compose file (absolute, inside the root) and follows its
// in-directory include and extends targets.
func (g *composeGuard) walkFile(abs string, bases []string, depth int) error {
	if g.visited[abs] || len(g.visited) >= guardMaxFiles || depth > guardMaxDepth {
		return nil
	}
	g.visited[abs] = true
	rel, err := filepath.Rel(g.rootReal, abs)
	if err != nil {
		return nil
	}
	data, err := readRootedFile(g.root, rel)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil // let Compose report the parse error
	}

	if err := g.walkIncludes(doc["include"], bases, depth); err != nil {
		return err
	}

	if secrets, ok := doc["secrets"].(map[string]any); ok {
		if err := g.checkFileEntries("secrets", secrets, bases); err != nil {
			return err
		}
	}
	if configs, ok := doc["configs"].(map[string]any); ok {
		if err := g.checkFileEntries("configs", configs, bases); err != nil {
			return err
		}
	}

	services, _ := doc["services"].(map[string]any)
	names := make([]string, 0, len(services))
	for n := range services {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		svc, _ := services[name].(map[string]any)
		if svc == nil {
			continue
		}
		if err := g.walkService(name, svc, bases, depth); err != nil {
			return err
		}
	}
	return nil
}

func (g *composeGuard) checkFileEntries(section string, entries map[string]any, bases []string) error {
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		entry, _ := entries[name].(map[string]any)
		if f, ok := entry["file"].(string); ok {
			if err := g.check(section+"."+name+".file", "", f, bases); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *composeGuard) walkIncludes(raw any, bases []string, depth int) error {
	list, _ := raw.([]any)
	for _, item := range list {
		var paths, envFiles []string
		projectDir := ""
		switch e := item.(type) {
		case string:
			paths = []string{e}
		case map[string]any:
			paths = stringsOf(e["path"])
			envFiles = stringsOf(e["env_file"])
			if pd, ok := e["project_directory"].(string); ok {
				projectDir = pd
			}
		default:
			continue
		}
		for _, p := range paths {
			v, ok := g.interpolate(p)
			if ok && isRemoteRef(v) {
				return &composeInputError{msg: "refusing compose input: include references a remote source"}
			}
		}
		for _, p := range paths {
			if err := g.check("include.path", "", p, bases); err != nil {
				return err
			}
		}
		if projectDir != "" {
			if err := g.check("include.project_directory", "", projectDir, bases); err != nil {
				return err
			}
		}
		for _, f := range envFiles {
			if err := g.check("include.env_file", "", f, bases); err != nil {
				return err
			}
		}
		for _, p := range paths {
			v, ok := g.interpolate(p)
			if !ok || v == "" {
				continue
			}
			abs, outside := g.resolve(bases, v)
			if outside {
				continue
			}
			sub := []string{filepath.Dir(abs)}
			if projectDir != "" {
				if pd, ok := g.interpolate(projectDir); ok && pd != "" {
					if pabs, out := g.resolve(bases, pd); !out {
						sub = []string{pabs}
					}
				}
			}
			if err := g.walkFile(abs, sub, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *composeGuard) walkService(name string, svc map[string]any, bases []string, depth int) error {
	if _, ok := svc["provider"]; ok {
		return &composeInputError{msg: fmt.Sprintf("refusing compose input: service %q uses a provider", name)}
	}

	// Compose resolves a relative extends.file against the working directory of
	// the load that reads the declaring file, which is bases: the project
	// directory for a root file, the include's project directory for an
	// included one, and for a file that was itself extended, that file's own
	// directory (the loader rewrites its extends.file onto it). Everything
	// declared in the extended service (env_file, build.context and the
	// rest) resolves against the extended file's directory, so that file is
	// walked with its own directory as the base.
	switch ext := svc["extends"].(type) {
	case map[string]any:
		if f, ok := ext["file"].(string); ok {
			if err := g.check("extends.file", name, f, bases); err != nil {
				return err
			}
			if v, ok := g.interpolate(f); ok && v != "" {
				if abs, outside := g.resolve(bases, v); !outside {
					if err := g.walkFile(abs, []string{filepath.Dir(abs)}, depth+1); err != nil {
						return err
					}
				}
			}
		}
	}

	for _, key := range []string{"env_file", "label_file"} {
		switch v := svc[key].(type) {
		case string:
			if err := g.check(key, name, v, bases); err != nil {
				return err
			}
		case []any:
			for _, item := range v {
				switch e := item.(type) {
				case string:
					if err := g.check(key, name, e, bases); err != nil {
						return err
					}
				case map[string]any:
					if p, ok := e["path"].(string); ok {
						if err := g.check(key, name, p, bases); err != nil {
							return err
						}
					}
				}
			}
		}
	}

	switch b := svc["build"].(type) {
	case string:
		return g.checkBuildContext(name, b, "", bases)
	case map[string]any:
		ctx, _ := b["context"].(string)
		df, _ := b["dockerfile"].(string)
		if err := g.checkBuildContext(name, ctx, df, bases); err != nil {
			return err
		}
		switch ac := b["additional_contexts"].(type) {
		case map[string]any:
			keys := make([]string, 0, len(ac))
			for k := range ac {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if s, ok := ac[k].(string); ok {
					if err := g.checkAdditionalContext(name, s, bases); err != nil {
						return err
					}
				}
			}
		case []any:
			for _, item := range ac {
				if s, ok := item.(string); ok {
					_, val, found := strings.Cut(s, "=")
					if !found {
						continue
					}
					if err := g.checkAdditionalContext(name, val, bases); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (g *composeGuard) checkAdditionalContext(service, raw string, bases []string) error {
	v, ok := g.interpolate(raw)
	if !ok || v == "" || isRemoteRef(v) || strings.HasPrefix(v, "service:") || strings.HasPrefix(v, "target:") {
		return nil
	}
	return g.check("build.additional_contexts", service, v, bases)
}

// checkBuildContext checks a build context and, for a local one, its
// dockerfile path (resolved against the context, as Compose does). A remote
// context is fetched by the daemon, so it and its dockerfile are left alone.
func (g *composeGuard) checkBuildContext(service, rawCtx, rawDockerfile string, bases []string) error {
	ctx, ok := g.interpolate(rawCtx)
	if !ok {
		return nil
	}
	if ctx == "" {
		ctx = "."
	}
	if isRemoteRef(ctx) || strings.HasPrefix(ctx, "github.com/") {
		return nil
	}
	if err := g.check("build.context", service, ctx, bases); err != nil {
		return err
	}
	df, ok := g.interpolate(rawDockerfile)
	if !ok || df == "" {
		return nil
	}
	ctxAbs, _ := g.resolve(bases, ctx)
	return g.check("build.dockerfile", service, df, []string{ctxAbs})
}

func stringsOf(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, i := range t {
			if s, ok := i.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
