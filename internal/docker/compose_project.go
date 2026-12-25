// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v4"

	applog "github.com/codeswhat/portwing/internal/log"
)

const (
	composeProjectLabel    = "com.docker.compose.project"
	composeWorkingDirLabel = "com.docker.compose.project.working_dir"

	// projectNameHashLen is the number of hex characters of the path digest
	// appended to every derived project name (40 bits).
	projectNameHashLen = 10
	// projectNamePrefixMax bounds the readable part of a derived name.
	projectNamePrefixMax = 40
	// maxComposeFileBytes bounds how much of one compose file is scanned for a
	// name.
	maxComposeFileBytes = 4 * 1024 * 1024
)

// ContainerLister is the slice of the Docker client the compose manager needs
// to find containers deployed by earlier Portwing versions. *Client satisfies
// it.
type ContainerLister interface {
	ListContainers(ctx context.Context, all bool) ([]ContainerJSON, error)
}

var (
	invalidProjectChars = regexp.MustCompile(`[^a-z0-9]+`)
	// composeNameInvalid mirrors how Compose derives a default project name
	// from a directory basename: lowercase, then drop everything outside
	// [a-z0-9_-].
	composeNameInvalid = regexp.MustCompile(`[^-_a-z0-9]+`)

	// Compose's default discovery (compose-go cli.DefaultFileNames and
	// DefaultOverrideFileNames, in order of preference): the first base file
	// that exists wins and the rest are ignored, then the first override file
	// that exists is layered on top. Only those two files are loaded.
	composeBaseFiles     = []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}
	composeOverrideFiles = []string{"compose.override.yml", "compose.override.yaml", "docker-compose.override.yml", "docker-compose.override.yaml"}
)

// deriveProjectName returns a unique, deterministic Compose project name for a
// stack directory, given its path relative to STACKS_DIR.
//
// The name is "<readable-prefix>-<hash>". The prefix is the lowercased path
// with every run of characters outside [a-z0-9] collapsed to a single "-"
// (trimmed, capped at 40 chars, "stack" when nothing is left). That step is
// lossy: "a/b-c" and "a-b/c" both normalize to "a-b-c". The suffix is the
// first 10 hex chars of the SHA-256 of the exact cleaned, slash-separated
// relative path, so directories that differ only in how they normalize still
// get different names. Distinct paths can only collide if their digests share
// a 40-bit prefix, which is negligible for the handful of stacks one agent
// manages. The result always matches ^[a-z0-9][a-z0-9_-]*$.
func deriveProjectName(relStackDir string) string {
	rel := filepath.ToSlash(filepath.Clean(relStackDir))
	sum := sha256.Sum256([]byte(rel))
	hash := hex.EncodeToString(sum[:])[:projectNameHashLen]

	prefix := invalidProjectChars.ReplaceAllString(strings.ToLower(rel), "-")
	prefix = strings.Trim(prefix, "-")
	prefix = strings.Trim(prefix[:min(len(prefix), projectNamePrefixMax)], "-")
	if prefix == "" {
		prefix = "stack"
	}
	return prefix + "-" + hash
}

// legacyProjectName returns the name Compose derives on its own from the stack
// directory's basename, which is what Portwing <= 1.3.0 ran every stack under
// because it passed --project-directory and never -p.
func legacyProjectName(projectDir string) string {
	name := composeNameInvalid.ReplaceAllString(strings.ToLower(filepath.Base(projectDir)), "")
	return strings.TrimLeft(name, "-_")
}

// stackDeclaresName reports whether the compose files Compose would load from
// the project directory set a top-level "name:". When they do, Portwing must
// not pass -p, because -p overrides the user's explicit name.
//
// Compose itself can't answer this: "docker compose config" always reports a
// name, defaulting to the directory basename, so an explicit "name: v2" is
// indistinguishable from the default in a directory called v2. So the files
// are parsed as YAML, with no subprocess or daemon.
//
// Only the files Compose loads count: buildCommand passes no -f, so Compose
// uses default discovery, which is one base file plus one override file (see
// composeBaseFiles). A stale docker-compose.yml next to a compose.yaml is never
// loaded and must not be read. COMPOSE_FILE would change that set, but
// buildEnv passes the process environment through except the agent's
// credentials, so a COMPOSE_FILE set on the agent is not modeled here. Reads go through os.Root so they stay
// beneath STACKS_DIR. An unparseable file is an error rather than a guess.
func (cm *ComposeManager) stackDeclaresName(stackDir string) (bool, error) {
	if _, err := cm.resolveStackRoot(stackDir); err != nil {
		return false, err
	}
	// resolveStackRoot already rejected absolute and escaping paths, so the
	// cleaned input is the directory's path relative to the stacks root.
	relDir := filepath.Clean(stackDir)

	root, err := os.OpenRoot(cm.stacksDir)
	if err != nil {
		return false, fmt.Errorf("opening stacks directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	declared := false
	for _, names := range [][]string{composeBaseFiles, composeOverrideFiles} {
		for _, file := range names {
			data, err := readRootedFile(root, filepath.Join(relDir, file))
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return false, fmt.Errorf("reading %s: %w", file, err)
			}
			name, err := composeFileName(data)
			if err != nil {
				return false, fmt.Errorf("parsing %s: %w", file, err)
			}
			// Later files override earlier ones; an absent or empty name
			// leaves the earlier one in place.
			if name != "" {
				declared = true
			}
			break // only the first existing file of each group is loaded
		}
	}
	return declared, nil
}

func readRootedFile(root *os.Root, name string) ([]byte, error) {
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxComposeFileBytes))
}

// composeFileName returns the top-level "name" of a compose file: the value of
// the root mapping's name key when it is a non-empty string, otherwise "". A
// file can hold several YAML documents, and like compose-go's loader this reads
// every one: the last non-empty name wins. An empty document has no name.
// Invalid YAML, or a root that isn't a mapping, is an error.
func composeFileName(data []byte) (string, error) {
	var found string
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc map[string]any
		if err := decoder.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return found, nil
			}
			return "", err
		}
		if name, _ := doc["name"].(string); strings.TrimSpace(name) != "" {
			found = strings.TrimSpace(name)
		}
	}
}

// hasLegacyDeployment reports whether containers already exist from a stack
// that Portwing <= 1.3.0 deployed from this exact directory. Those carry
// com.docker.compose.project=<basename> AND
// com.docker.compose.project.working_dir=<projectDir>. The working_dir label is
// what keeps this from adopting another directory's project: customer-a/v2 and
// customer-b/v2 share the project label "v2" but not the working directory.
func (cm *ComposeManager) hasLegacyDeployment(ctx context.Context, projectDir, legacyName string) (bool, error) {
	if cm.lister == nil || legacyName == "" {
		return false, nil
	}
	containers, err := cm.lister.ListContainers(ctx, true)
	if err != nil {
		return false, err
	}
	want := filepath.Clean(projectDir)
	wantResolved := evalSymlinksOrSelf(want)
	for _, c := range containers {
		if c.Labels[composeProjectLabel] != legacyName {
			continue
		}
		dir := c.Labels[composeWorkingDirLabel]
		if dir == "" {
			continue
		}
		dir = filepath.Clean(dir)
		if dir == want || evalSymlinksOrSelf(dir) == wantResolved {
			return true, nil
		}
	}
	return false, nil
}

func evalSymlinksOrSelf(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

// projectNameFor decides the value for -p. An empty result means "don't pass
// -p" because the stack's compose file names its own project.
//
// Order: an explicit top-level name wins; then an already-running legacy
// deployment keeps its basename project so upgrading doesn't orphan it (the
// next "up --remove-orphans" under a new name would otherwise leave the old
// containers running next to fresh ones); otherwise the derived unique name.
func (cm *ComposeManager) projectNameFor(ctx context.Context, stackDir, projectDir string) (string, error) {
	declared, err := cm.stackDeclaresName(stackDir)
	if err != nil {
		return "", fmt.Errorf("checking compose project name: %w", err)
	}
	return cm.projectNameGiven(ctx, stackDir, projectDir, declared)
}

// declaresName reads only the Compose files selected through the same open
// stack directory used for metadata, including when that directory is pinned.
func (g *composeGuard) declaresName(files []string) (bool, error) {
	declared := false
	for _, file := range files {
		rel, err := g.relative(file)
		if err != nil {
			return false, refuse("a compose file could not be resolved to find the project name")
		}
		links := 0
		rel, err = g.resolve(".", rel, false, &links)
		if err != nil {
			return false, refuse("a compose file could not be resolved to find the project name")
		}
		named, err := composeFileDeclaresName(g.stack, rel)
		if err != nil {
			return false, err
		}
		declared = declared || named
	}
	return declared, nil
}

// declaresNameInFiles reports whether any of the validated compose files sets
// a top-level "name:". Each file is read whole, under the guard's size limit.
func declaresNameInFiles(stacksDir, projectDir string, files []string) (bool, error) {
	root, err := os.OpenRoot(stacksDir)
	if err != nil {
		return false, refuse("the stacks directory could not be opened to find the project name")
	}
	defer func() { _ = root.Close() }()
	base, err := filepath.Abs(stacksDir)
	if err != nil || !filepath.IsAbs(projectDir) {
		return false, refuse("the stacks directory could not be resolved to find the project name")
	}
	// Resolve existing aliases before deriving the relative names. The actual
	// reads still run through the open roots if a path changes after resolution.
	base = evalSymlinksOrSelf(base)
	projectDir = evalSymlinksOrSelf(projectDir)
	stackPath, err := filepath.Rel(base, projectDir)
	if err != nil || !filepath.IsLocal(stackPath) {
		return false, refuse("the stack directory could not be resolved to find the project name")
	}
	stack, err := root.OpenRoot(stackPath)
	if err != nil {
		return false, refuse("the stack directory could not be opened to find the project name")
	}
	defer func() { _ = stack.Close() }()
	return declaresNameAtStackRoot(stack, projectDir, files)
}

func declaresNameAtStackRoot(stack *os.Root, projectDir string, files []string) (bool, error) {
	declared := false
	for _, file := range files {
		rel, err := filepath.Rel(projectDir, evalSymlinksOrSelf(file))
		if err != nil || !filepath.IsLocal(rel) {
			return false, refuse("a compose file could not be resolved to find the project name")
		}
		named, err := composeFileDeclaresName(stack, rel)
		if err != nil {
			return false, err
		}
		declared = declared || named
	}
	return declared, nil
}

func composeFileDeclaresName(stack *os.Root, rel string) (bool, error) {
	data, err := readCappedFile(stack, rel, guardMaxFileBytes)
	if err != nil {
		return false, refuseRead("a compose file could not be read to find the project name", err)
	}
	name, err := composeFileName(data)
	if err != nil {
		return false, refuse("a compose file could not be parsed to find the project name")
	}
	return name != "", nil
}

// readCappedFile reads a regular file in full, refusing one over limit bytes
// instead of returning a prefix of it. The file is opened below root without
// blocking and its type is checked on the descriptor, so a FIFO swapped in for
// a compose file after the guard's own check can't hold the open past the
// caller's deadline.
func readCappedFile(root *os.Root, path string, limit int64) ([]byte, error) {
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readCappedRegular(f, limit)
}

func readCappedRegular(f fs.File, limit int64) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}

// projectNameGiven is the part of projectNameFor after the compose files have
// been scanned for an explicit name.
func (cm *ComposeManager) projectNameGiven(ctx context.Context, stackDir, projectDir string, declared bool) (string, error) {
	if declared {
		return "", nil
	}

	legacy := legacyProjectName(projectDir)
	adopt, err := cm.hasLegacyDeployment(ctx, projectDir, legacy)
	if err != nil {
		return "", fmt.Errorf("checking for existing deployment: %w", err)
	}
	if adopt {
		if _, seen := cm.adoptionLogged.LoadOrStore(projectDir, struct{}{}); !seen {
			slog.Info("adopting existing compose project for stack deployed by an earlier Portwing version",
				"stack_dir", applog.Sanitize(stackDir), "project", applog.Sanitize(legacy))
		}
		return legacy, nil
	}
	return deriveProjectName(stackDir), nil
}
