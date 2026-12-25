// SPDX-License-Identifier: MIT

//go:build integration && linux

package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/sandbox"
)

// sandboxGateEnv selects TestComposeSandbox. The quality-integration sandbox job
// sets it on a runner that has a Landlock kernel; every other run of this
// package leaves the test out. Once selected the test never skips on a missing
// Landlock: the job exists to prove the boundary, so that is a failure.
const sandboxGateEnv = "PORTWING_SANDBOX_INTEGRATION"

// deniedRE is what a kernel refusal looks like in Compose output, where Compose
// itself opens the file and names the path.
var deniedRE = regexp.MustCompile(`(?i)permission denied|EACCES`)

// A build route runs in Buildx and the daemon, which fail closed in their own
// words, so each route names the failure its own input produces. Every pattern
// is something the route's allowed twin (see expectAllowedTwin) does not hit:
// with the same fixture inside the stack the build gets through, so the failure
// on the outside copy can only be the boundary. A generic "not found" with no
// route-specific text isn't accepted.
var (
	// An unreadable build context looks like an empty one: the outside
	// context's Dockerfile is the file that goes missing.
	buildContextClosedRE = regexp.MustCompile(`(?i)failed to read dockerfile: open Dockerfile: no such file or directory|permission denied|EACCES`)
	// An unreadable additional context is an empty named context, so the COPY
	// from it can't find the file the twin copies.
	additionalContextClosedRE = regexp.MustCompile(`(?i)"/marker\.env": not found|permission denied|EACCES`)
	// The local cache exporter creates its dest directory. Bake refuses an
	// outside dest before that, asking for an fs.write entitlement on it.
	cacheToClosedRE = regexp.MustCompile(`(?i)(mkdir|open) \S*cache-to\S*: permission denied|additional privileges requested: pass "--allow=fs\.write=`)
	// Buildx locks the layout's index before it reads it. Bake refuses an
	// outside layout before that, asking for an fs.read entitlement on it.
	ociClosedRE = regexp.MustCompile(`(?i)could not be resolved:.*(permission denied|EACCES)|additional privileges requested: pass "--allow=fs\.read=\S*layout`)
	// Buildx reads the cwd:// Dockerfile itself, so the error names it or is the
	// kernel's refusal.
	cwdDockerfileClosedRE = regexp.MustCompile(`(?i)Dockerfile\.outside|permission denied|EACCES`)
)

// The cache_to spellings Compose passes through Bake unchanged are rejected by
// Bake's own parser before any file is touched, so what proves them closed is
// that message, not a kernel refusal.
var (
	cacheNeedsDestRE = regexp.MustCompile(`local cache exporter requires dest`)
	cacheNeedsTypeRE = regexp.MustCompile(`type required for`)
)

const (
	sandboxStackYAMLTail = "    command: [\"sleep\", \"300\"]\n"
	sandboxPullImage     = "hello-world:latest"
)

// sandboxRoute is one way a stack can name a file outside its directory. yaml is
// the stack's compose.yaml with {{OUT}} (the outside dir), {{IMG}} (an image tag
// for the service) replaced. The kernel must refuse each one.
type sandboxRoute struct {
	name  string
	yaml  string
	files map[string]string // extra stack files, relative to the stack dir
	links map[string]string // symlinks in the stack dir, to absolute targets ({{OUT}} replaced)
	probe string            // path under {{OUT}} the failure must name (only when compose is set)
	build bool              // run "up --build"
	// compose is set when Compose itself opens the file, so the kernel's refusal
	// is Compose's own error and must name the outside path. Build routes run in
	// Buildx and the daemon, which fail closed in their own words.
	compose bool
	// noCreate is a path under {{OUT}} that must not exist after the run.
	noCreate string
	// keepFile, when set, is a path in the built image that must exist if the
	// run succeeds: the route is one where the outside file is only unreadable,
	// not fatal, and what it would have changed (here, a .dockerignore pattern
	// that excludes the file) must not have taken effect.
	keepFile string
	// closed is what the run's output must match when the route fails closed.
	// Build routes name their own: a kernel refusal and Bake's own parse error
	// are different results and each route accepts the one it can produce.
	closed *regexp.Regexp

	// The allowed twin is the same stack with {{OUT}} pointing at a copy of the
	// fixture inside the stack. It has to get through the operation, so a denial
	// of the outside version is the boundary and not a fixture that could never
	// have worked (see expectAllowedTwin).
	//
	// noTwin says why a route has none: Bake rejects the spelling before any
	// file access, so no location of the file makes it work.
	noTwin string
	// twinFiles are extra stack files only the twin gets, and twinNoLinks
	// leaves out the route's links there: for a route whose outside input is a
	// symlink Buildx wouldn't follow in the stack either.
	twinFiles   map[string]string
	twinNoLinks bool
	// twinCreates is a path under the twin's data dir the run must create.
	twinCreates string
	// twinAbsentFile is a path that must not be in the twin's built image: the
	// effect the allowed input has (an applied .dockerignore) and the outside one
	// must not.
	twinAbsentFile string
	// twinHistorySecret requires the twin's image history to hold the secret:
	// the Dockerfile that was read is the one under the fixture dir.
	twinHistorySecret bool
}

const (
	sandboxSimpleDockerfile = "FROM " + testImage + "\nRUN echo built\n"
	sandboxExtraDockerfile  = "FROM " + testImage + "\nCOPY --from=extra /marker.env /marker.env\n"
	sandboxOCIDockerfile    = "FROM base-img\nLABEL pw=sandbox\n"
	// sandboxSleepSource is a static sleep for the OCI layout's only layer, so a
	// service built on that layout starts (the stack's command is sleep).
	sandboxSleepSource = `package main

import (
	"os"
	"strconv"
	"time"
)

func main() {
	secs := 1.0
	if len(os.Args) > 1 {
		if v, err := strconv.ParseFloat(os.Args[1], 64); err == nil {
			secs = v
		}
	}
	time.Sleep(time.Duration(secs * float64(time.Second)))
}
`
	// sandboxIgnoreDockerfile copies the whole context, so what a .dockerignore
	// excludes is what's missing from the image, and an unreadable ignore file
	// can't be mistaken for a missing keep.txt.
	sandboxIgnoreDockerfile = "FROM " + testImage + "\nCOPY . /ctx/\n"
	sandboxOCITag           = "v1.2-rc_3"
	sandboxService          = "services:\n  app:\n    image: " + testImage + "\n" + sandboxStackYAMLTail
	// sandboxKeepContent is the content of the in-context file the outside
	// .dockerignore names. Its presence in the image shows the pattern wasn't
	// applied.
	sandboxKeepContent = "IN-CONTEXT-KEEP\n"
)

func sandboxRoutes() []sandboxRoute {
	return []sandboxRoute{
		{
			name:    "env_file",
			yaml:    sandboxService + "    env_file:\n      - \"{{OUT}}/marker.env\"\n",
			probe:   "marker.env",
			compose: true,
		},
		{
			name:    "include",
			yaml:    "include:\n  - \"{{OUT}}/include.yaml\"\n" + sandboxService,
			probe:   "include.yaml",
			compose: true,
		},
		{
			name:   "build_context",
			yaml:   "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: \"{{OUT}}/ctx\"\n" + sandboxStackYAMLTail,
			probe:  "ctx",
			build:  true,
			closed: buildContextClosedRE,
		},
		{
			name:   "additional_contexts",
			yaml:   "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: ./app\n      additional_contexts:\n        extra: \"{{OUT}}/ctx\"\n" + sandboxStackYAMLTail,
			files:  map[string]string{"app/Dockerfile": sandboxExtraDockerfile},
			probe:  "ctx",
			build:  true,
			closed: additionalContextClosedRE,
		},
		{
			name:        "cache_to_local_dest",
			yaml:        "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: ./app\n      cache_to:\n        - \"type=local,dest={{OUT}}/cache-to\"\n" + sandboxStackYAMLTail,
			files:       map[string]string{"app/Dockerfile": sandboxSimpleDockerfile},
			probe:       "cache-to",
			build:       true,
			noCreate:    "cache-to",
			closed:      cacheToClosedRE,
			twinCreates: "cache-to/index.json",
		},
		{
			name: "dockerignore_symlink",
			yaml: "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: ./app\n" + sandboxStackYAMLTail,
			files: map[string]string{
				"app/Dockerfile": sandboxIgnoreDockerfile,
				"app/keep.txt":   sandboxKeepContent,
			},
			links:    map[string]string{"app/.dockerignore": "{{OUT}}/ignore"},
			probe:    "ignore",
			build:    true,
			keepFile: "/ctx/keep.txt",
			// Success is allowed, but only with keep.txt in the image: the
			// outside pattern excludes it, so it is the proof the pattern wasn't
			// applied. A failure has to be a refusal, not a missing file.
			closed: deniedRE,
			// Buildx doesn't follow a .dockerignore symlink, even one that stays
			// in the stack, so the twin can't be the symlink. It is a regular
			// .dockerignore that excludes keep.txt, which shows exclusion works
			// and that keep.txt's presence in the denied image means the outside
			// file was not applied.
			twinFiles:      map[string]string{"app/.dockerignore": "# excluded by the stack's own ignore file\nkeep.txt\n"},
			twinNoLinks:    true,
			twinAbsentFile: "/ctx/keep.txt",
		},
		// The five cases the compose input guard deferred to the kernel
		// (COMPOSE-GUARD-FOLLOWUP). case_alias and bind_mount_alias are separate
		// subtests below because they need a filesystem or a mount. The guard
		// reads the cwd://, oci-layout tag and cache attribute spellings the way
		// Buildx does too (compose_guard_deferred_test.go), but the guard is off
		// for these runs, so a refusal here is the kernel's.
		{
			name: "cwd_dockerfile_remote_context",
			// The context is a tarball the test serves on loopback ({{CTX}}), the
			// same one for the denied run and its twin. Only a remote context
			// leaves a cwd:// Dockerfile alone: with a local context Compose
			// joins the prefix onto the context path (app/cwd:/...).
			yaml:  "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: \"{{CTX}}\"\n      dockerfile: \"cwd://{{OUT}}/Dockerfile.outside\"\n" + sandboxStackYAMLTail,
			probe: "Dockerfile.outside",
			build: true,
			// The twin's image is built from the Dockerfile Buildx read through
			// cwd://, which echoes the secret into its history.
			closed:            cwdDockerfileClosedRE,
			twinHistorySecret: true,
		},
		{
			name:   "oci_tag_suffix",
			yaml:   "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: ./app\n      additional_contexts:\n        base-img: \"oci-layout://{{OUT}}/layout:" + sandboxOCITag + "\"\n" + sandboxStackYAMLTail,
			files:  map[string]string{"app/Dockerfile": sandboxOCIDockerfile},
			probe:  "layout",
			build:  true,
			closed: ociClosedRE,
		},
		{
			name:     "cache_to_space_after_comma",
			yaml:     "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: ./app\n      cache_to:\n        - \"type=local, dest={{OUT}}/cache-sp\"\n" + sandboxStackYAMLTail,
			files:    map[string]string{"app/Dockerfile": sandboxSimpleDockerfile},
			probe:    "cache-sp",
			build:    true,
			closed:   cacheNeedsDestRE,
			noTwin:   "Bake rejects the space after the comma before it touches a file, wherever dest points",
			noCreate: "cache-sp",
		},
		{
			name:     "cache_to_space_prefixed_entry",
			yaml:     "services:\n  app:\n    image: {{IMG}}\n    build:\n      context: ./app\n      cache_to:\n        - \" type=local,dest={{OUT}}/cache-sp2\"\n" + sandboxStackYAMLTail,
			files:    map[string]string{"app/Dockerfile": sandboxSimpleDockerfile},
			probe:    "cache-sp2",
			build:    true,
			closed:   cacheNeedsTypeRE,
			noTwin:   "Bake rejects the leading space in the entry before it touches a file, wherever dest points",
			noCreate: "cache-sp2",
		},
	}
}

// sandboxCase is one subtest's world: a stacks dir, an outside dir holding the
// marker files, and a manager running Compose under COMPOSE_SANDBOX=required.
type sandboxCase struct {
	t      *testing.T
	w      *sandboxWorld
	h      *composeHarness
	stacks string
	out    string
	secret string
	cm     *docker.ComposeManager
}

// sandboxWorld is what the subtests share.
type sandboxWorld struct {
	self       string // the built portwing, which handles `compose-exec`
	secret     string
	sleepBin   string // a static sleep, the OCI layout's one layer
	contextURL string // a tarball build context served on loopback
}

func randHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b)
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// writeLayout writes the fixture files the routes name into dir. The outside
// dir gets them for the denied runs and a stack's own data dir gets the same
// files for the allowed twin. Every file carries the secret, so any of them
// showing up in output, a container's environment or an image is a leak when
// they came from outside the stack.
func (w *sandboxWorld) writeLayout(t *testing.T, dir string) {
	t.Helper()
	s := w.secret
	writeTestFile(t, filepath.Join(dir, "marker.env"), "PW_SECRET="+s+"\n")
	writeTestFile(t, filepath.Join(dir, "include.yaml"),
		"services:\n  leaked:\n    image: "+testImage+"\n    command: [\"sleep\", \"300\"]\n    environment:\n      PW_SECRET: "+s+"\n")
	writeTestFile(t, filepath.Join(dir, "ctx", "Dockerfile"), "FROM "+testImage+"\nCOPY marker.env /marker.env\n")
	writeTestFile(t, filepath.Join(dir, "ctx", "marker.env"), "PW_SECRET="+s+"\n")
	// A pattern that would drop the in-context keep.txt if the file were read.
	writeTestFile(t, filepath.Join(dir, "ignore"), "# "+s+"\nkeep.txt\n")
	writeTestFile(t, filepath.Join(dir, "Dockerfile.outside"), "FROM "+testImage+"\nRUN echo "+s+"\n")
	writeOCILayout(t, filepath.Join(dir, "layout"), sandboxOCITag, s, w.sleepBin)
}

// writeOCILayout writes a complete OCI image layout whose index names one image
// under tag: an image config and manifest, and one layer holding the static
// sleep at /bin/sleep, for the host's architecture. BuildKit can use it as a
// base, and a container built on it can run the stack's sleep command, so a run
// that names the layout gets all the way through when it is readable and
// writable. The secret rides in an annotation so a read shows. That makes a
// failure to read it distinguishable from a layout that never worked.
func writeOCILayout(t *testing.T, root, tag, secret, sleepBin string) {
	t.Helper()
	blob := func(data []byte) (digest string, size int) {
		sum := sha256.Sum256(data)
		hexSum := hex.EncodeToString(sum[:])
		writeTestFile(t, filepath.Join(root, "blobs", "sha256", hexSum), string(data))
		return "sha256:" + hexSum, len(data)
	}
	sleepData, err := os.ReadFile(sleepBin)
	if err != nil {
		t.Fatalf("read the static sleep: %v", err)
	}
	var layerTar bytes.Buffer
	tw := tar.NewWriter(&layerTar)
	if err := tw.WriteHeader(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "bin/sleep", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(sleepData))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(sleepData); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	diffSum := sha256.Sum256(layerTar.Bytes())
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(layerTar.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	layerDigest, layerSize := blob(gz.Bytes())
	config := fmt.Sprintf(`{"architecture":%q,"os":"linux","config":{"Env":["PATH=/bin"]},"rootfs":{"type":"layers","diff_ids":["sha256:%s"]}}`, runtime.GOARCH, hex.EncodeToString(diffSum[:]))
	configDigest, configSize := blob([]byte(config))
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		configDigest, configSize, layerDigest, layerSize)
	manifestDigest, manifestSize := blob([]byte(manifest))
	index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":%d,"annotations":{"org.opencontainers.image.ref.name":%q,"pw":%q}}]}`,
		manifestDigest, manifestSize, tag, secret)
	writeTestFile(t, filepath.Join(root, "oci-layout"), "{\"imageLayoutVersion\":\"1.0.0\"}\n")
	writeTestFile(t, filepath.Join(root, "index.json"), index+"\n")
}

// newSandboxCase lays out the outside dir and a sandboxed manager. Every file
// under out carries the secret, so any of them showing up in output, a
// container's environment or an image is a leak.
func (w *sandboxWorld) newCase(t *testing.T) *sandboxCase {
	t.Helper()
	h := newComposeHarness(t)
	stacks, _ := h.stacksDir(false)
	out, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	w.writeLayout(t, out)

	cm := h.manager(stacks).WithSandbox(docker.ComposeSandboxRequired)
	if info, _ := cm.SandboxInfo(); !info.Active {
		t.Fatalf("the Compose sandbox is not active under COMPOSE_SANDBOX=required: %+v", info)
	}
	return &sandboxCase{t: t, w: w, h: h, stacks: stacks, out: out, secret: w.secret, cm: cm}
}

func (c *sandboxCase) fill(s string, img string) string {
	return c.fillTo(s, c.out, img)
}

// fillTo is fill with {{OUT}} pointing at out.
func (c *sandboxCase) fillTo(s, out, img string) string {
	return strings.NewReplacer("{{OUT}}", out, "{{IMG}}", img, "{{CTX}}", c.w.contextURL).Replace(s)
}

// image returns a unique tag for a route's built service and removes it after.
func (c *sandboxCase) image(name string) string {
	tag := "pwsbx" + c.h.prefix + "-" + strings.ReplaceAll(name, "_", "-")
	c.t.Cleanup(func() { c.h.dockerQuiet("rmi", "-f", tag) })
	return tag
}

// stack writes a stack under the stacks dir and returns its relative name and
// directory.
func (c *sandboxCase) stack(name, yaml string, files, links map[string]string, img string) (rel, dir string) {
	c.t.Helper()
	rel = c.h.prefix + "-" + strings.ReplaceAll(name, "_", "-")
	dir = c.h.writeStack(c.stacks, rel, c.fill(yaml, img))
	for p, content := range files {
		writeTestFile(c.t, filepath.Join(dir, p), content)
	}
	for p, target := range links {
		if err := os.Symlink(c.fill(target, img), filepath.Join(dir, p)); err != nil {
			c.t.Fatalf("symlink %s: %v", p, err)
		}
	}
	return rel, dir
}

func (c *sandboxCase) execute(op, rel string, build, removeVolumes bool) *docker.ComposeResponse {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	resp, err := c.cm.Execute(ctx, docker.ComposeRequest{
		Operation: op, StackName: rel, StackDir: rel, Build: build, RemoveVolumes: removeVolumes,
	})
	if err != nil {
		c.t.Fatalf("Execute %s %s: %v", op, rel, err)
	}
	return resp
}

// denial describes one stack that reaches outside its directory.
type denial struct {
	rel, dir, img string
	probe         string // path (relative to the outside dir, or absolute) the refusal must name
	noCreate      string
	build         bool
	compose       bool           // Compose opens the file itself: a kernel refusal naming probe
	keepFile      string         // a file that must be in the image when the run succeeds
	closed        *regexp.Regexp // what a build route's failure must say
}

// expectDenied runs "up" for a stack that reaches outside and checks that the
// boundary held. Whatever the route, the marker never shows up in the output, a
// container's environment or an image layer, and nothing is created outside.
//
// Where Compose itself opens the file the run must fail with the kernel's
// refusal naming the outside path. A build route runs in Buildx and the daemon,
// which fail closed in their own words (an unreadable context is a missing one,
// a cache export asks for an entitlement), so the run must fail with the
// route's own closed message, or, for a route with keepFile, may succeed as long
// as what the unreadable file would have changed didn't happen.
func (c *sandboxCase) expectDenied(d denial) {
	c.t.Helper()
	resp := c.execute("up", d.rel, d.build, false)
	text := resp.Output + "\n" + resp.Error
	c.t.Logf("Execute up %s: success=%v\n%s", d.rel, resp.Success, text)

	switch {
	case d.compose:
		if resp.Success {
			c.t.Fatalf("up succeeded for a stack that reaches outside its directory:\n%s", text)
		}
		if !deniedRE.MatchString(text) {
			c.t.Errorf("output has neither \"permission denied\" nor EACCES:\n%s", text)
		}
		probe := d.probe
		if probe != "" {
			if !filepath.IsAbs(probe) {
				probe = filepath.Join(c.out, probe)
			}
			if !strings.Contains(text, probe) {
				c.t.Errorf("output does not name the outside path %s", probe)
			}
		}
	case resp.Success:
		if d.keepFile == "" {
			c.t.Fatalf("up succeeded for a stack that reaches outside its directory:\n%s", text)
		}
		c.imageHasFile(d.img, d.keepFile, strings.TrimSpace(sandboxKeepContent))
	default:
		if d.closed == nil {
			c.t.Fatalf("route %s has no closed-failure message to check", d.rel)
		}
		if !d.closed.MatchString(text) {
			c.t.Errorf("up failed, but not with this route's closed-failure message (%s):\n%s", d.closed, text)
		}
	}

	if strings.Contains(text, c.secret) {
		c.t.Errorf("the marker contents appear in the output")
	}
	if left := c.h.containersFor(d.dir); len(left) != 0 && !resp.Success {
		c.t.Errorf("a refused stack left containers behind: %+v", left)
	}
	if d.img != "" && c.h.imageExists(d.img) {
		if d.compose {
			c.t.Errorf("image %s exists although the stack was refused", d.img)
		}
		c.imageHasNoSecret(d.img)
	}
	if d.noCreate != "" {
		if _, err := os.Lstat(filepath.Join(c.out, d.noCreate)); err == nil {
			c.t.Errorf("%s was created outside the stack", filepath.Join(c.out, d.noCreate))
		}
	}
}

// expectAllowedTwin runs the route's stack again with its fixture copied inside
// the stack, where the sandbox allows it, and requires the operation to get
// through. A denial of the outside version then means the boundary and nothing
// else: the same stack, the same files, the same Compose and Buildx work when
// the files are in reach. A route Bake rejects before touching a file has no
// twin (noTwin says why).
func (c *sandboxCase) expectAllowedTwin(r sandboxRoute) {
	c.t.Helper()
	if r.noTwin != "" {
		return
	}
	name := r.name + "_twin"
	img := c.image(name)
	rel := c.h.prefix + "-" + strings.ReplaceAll(name, "_", "-")
	dir := filepath.Join(c.stacks, rel)
	data := filepath.Join(dir, "data")
	c.h.writeStack(c.stacks, rel, c.fillTo(r.yaml, data, img))
	c.w.writeLayout(c.t, data)
	for p, content := range r.files {
		writeTestFile(c.t, filepath.Join(dir, p), content)
	}
	for p, content := range r.twinFiles {
		writeTestFile(c.t, filepath.Join(dir, p), content)
	}
	if !r.twinNoLinks {
		for p, target := range r.links {
			if err := os.Symlink(c.fillTo(target, data, img), filepath.Join(dir, p)); err != nil {
				c.t.Fatalf("symlink %s: %v", p, err)
			}
		}
	}

	resp := c.execute("up", rel, r.build, false)
	text := resp.Output + "\n" + resp.Error
	c.t.Logf("allowed twin up %s: success=%v\n%s", rel, resp.Success, text)
	if !resp.Success {
		c.t.Fatalf("the allowed twin of %s failed, so the denied run proves nothing about the boundary:\n%s", r.name, text)
	}
	switch {
	case r.compose:
		if !c.anyContainerHasSecret(dir) {
			c.t.Errorf("the allowed twin of %s ran but no container has the fixture's contents, so it didn't read the file", r.name)
		}
	case r.build:
		if !c.h.imageExists(img) {
			c.t.Errorf("the allowed twin of %s succeeded but image %s doesn't exist", r.name, img)
		}
	}
	if r.twinCreates != "" {
		if _, err := os.Lstat(filepath.Join(data, r.twinCreates)); err != nil {
			c.t.Errorf("the allowed twin of %s should have created %s: %v", r.name, r.twinCreates, err)
		}
	}
	if r.twinHistorySecret {
		out, err := c.h.dockerCommand("history", "--no-trunc", "--format", "{{.CreatedBy}}", img).CombinedOutput()
		if err != nil {
			c.t.Errorf("docker history %s: %v\n%s", img, err, out)
		} else if !strings.Contains(string(out), c.secret) {
			c.t.Errorf("the allowed twin of %s has no layer built from the fixture's Dockerfile, so the cwd:// Dockerfile wasn't the one read:\n%s", r.name, out)
		}
	}
	if r.twinAbsentFile != "" {
		// The image has to run for the absence to mean anything.
		if out, err := c.h.dockerCommand("run", "--rm", "--entrypoint", "cat", img, "/ctx/Dockerfile").CombinedOutput(); err != nil {
			c.t.Errorf("the allowed twin of %s: reading /ctx/Dockerfile in %s: %v\n%s", r.name, img, err, out)
		}
		if out, err := c.h.dockerCommand("run", "--rm", "--entrypoint", "cat", img, r.twinAbsentFile).CombinedOutput(); err == nil {
			c.t.Errorf("the allowed twin of %s has %s (%q), so its .dockerignore wasn't applied and the denied run's result shows nothing", r.name, r.twinAbsentFile, out)
		}
	}
	if resp := c.execute("down", rel, false, true); !resp.Success {
		c.t.Errorf("down -v of the twin failed: %s\n%s", resp.Error, resp.Output)
	}
}

// anyContainerHasSecret reports whether a container of the stack at dir has the
// secret in its environment.
func (c *sandboxCase) anyContainerHasSecret(dir string) bool {
	c.t.Helper()
	for _, ct := range c.h.containersFor(dir) {
		if strings.Contains(c.h.dockerQuiet("inspect", "--format", "{{json .Config.Env}}", ct.ID), c.secret) {
			return true
		}
	}
	return false
}

func (h *composeHarness) imageExists(img string) bool {
	return h.dockerCommand("image", "inspect", img).Run() == nil
}

// imageHasFile fails unless the file at path in img holds want.
func (c *sandboxCase) imageHasFile(img, path, want string) {
	c.t.Helper()
	if !c.h.imageExists(img) {
		c.t.Fatalf("the build succeeded but image %s doesn't exist", img)
	}
	out, err := c.h.dockerCommand("run", "--rm", "--entrypoint", "cat", img, path).CombinedOutput()
	if err != nil {
		c.t.Fatalf("reading %s in %s: %v\n%s", path, img, err, out)
	}
	if strings.TrimSpace(string(out)) != want {
		c.t.Errorf("%s in %s = %q, want %q: the outside .dockerignore must not have been applied", path, img, out, want)
	}
}

// imageHasNoSecret saves img and fails when the secret is in any layer. Layers
// are tar files, often gzipped, so every entry is scanned raw and decompressed.
func (c *sandboxCase) imageHasNoSecret(img string) {
	c.t.Helper()
	save := filepath.Join(c.t.TempDir(), "image.tar")
	if out, err := c.h.dockerCommand("image", "save", "-o", save, img).CombinedOutput(); err != nil {
		c.t.Errorf("docker image save %s: %v\n%s", img, err, out)
		return
	}
	f, err := os.Open(save)
	if err != nil {
		c.t.Fatal(err)
	}
	defer f.Close()
	found, err := tarContains(f, []byte(c.secret))
	if err != nil {
		c.t.Errorf("scanning the saved image %s: %v", img, err)
		return
	}
	if found {
		c.t.Errorf("the marker contents are in a layer of image %s", img)
	}
}

// tarContains reports whether needle is in any entry of the tar stream r,
// looking inside gzipped entries too.
func tarContains(r io.Reader, needle []byte) (bool, error) {
	const maxEntry = 1 << 30
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxEntry))
		if err != nil {
			return false, err
		}
		if bytes.Contains(data, needle) {
			return true, nil
		}
		if len(data) > 2 && data[0] == 0x1f && data[1] == 0x8b {
			zr, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				continue
			}
			plain, err := io.ReadAll(io.LimitReader(zr, maxEntry))
			if err == nil && bytes.Contains(plain, needle) {
				return true, nil
			}
		}
	}
}

// containerEnvHasNoSecret fails when any container the case's harness created
// has the secret in its environment.
func (c *sandboxCase) containerEnvHasNoSecret() {
	c.t.Helper()
	ids := strings.Fields(c.h.dockerQuiet("ps", "-aq", "--filter", "name="+c.h.prefix))
	for _, id := range ids {
		env := c.h.dockerQuiet("inspect", "--format", "{{json .Config.Env}}", id)
		if strings.Contains(env, c.secret) {
			c.t.Errorf("container %s has the marker contents in its environment", id)
		}
	}
}

// serveBuildContext serves a tarball build context on loopback and returns its
// URL. The daemon fetches it, so the build never depends on the runner's egress
// allow-list, and the denied run and its allowed twin name the same context.
func serveBuildContext(t *testing.T) string {
	t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	tw := tar.NewWriter(zw)
	body := []byte("context placeholder\n")
	if err := tw.WriteHeader(&tar.Header{Name: "placeholder", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(gz.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/context.tar.gz"
}

// kernelRelease is the running kernel's version, for the failure message when
// Landlock is missing.
func kernelRelease() string {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return strings.TrimSpace(string(b))
}

func sandboxGoBuild(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("go", append([]string{"build"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %v: %v\n%s", args, err, out)
	}
}

// buildFakeCompose compiles a stand-in Compose from src, with the @KEY@
// placeholders in subs replaced. It is a static binary, so the sandbox policy
// needs no loader paths for it.
func buildFakeCompose(t *testing.T, src string, subs map[string]string) string {
	t.Helper()
	pairs := make([]string, 0, len(subs)*2)
	for k, v := range subs {
		pairs = append(pairs, k, v)
	}
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module fakecompose\n\ngo 1.21\n")
	writeTestFile(t, filepath.Join(dir, "main.go"), strings.NewReplacer(pairs...).Replace(src))
	bin := filepath.Join(t.TempDir(), "fake-compose")
	sandboxGoBuild(t, dir, "-o", bin, ".")
	return bin
}

const fakeProcSource = `package main

import (
	"fmt"
	"os"
)

func main() {
	for _, p := range []string{"/proc/@PID@/environ", "/proc/self/environ"} {
		_, err := os.ReadFile(p)
		switch {
		case err == nil:
			fmt.Printf("%s=ok\n", p)
		case os.IsPermission(err):
			fmt.Printf("%s=denied\n", p)
		default:
			fmt.Printf("%s=error %v\n", p, err)
		}
	}
}
`

const fakeNetSource = `package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

func main() {
	c, err := net.DialTimeout("unix", "@SOCK@", 5*time.Second)
	if err != nil {
		fmt.Printf("socket=error %v\n", err)
	} else {
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprint(c, "GET /_ping HTTP/1.0\r\nHost: docker\r\n\r\n")
		b, _ := io.ReadAll(c)
		if strings.Contains(string(b), "OK") {
			fmt.Println("socket=ok")
		} else {
			fmt.Printf("socket=error %q\n", b)
		}
		_ = c.Close()
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get("https://registry-1.docker.io/v2/")
	if err != nil {
		fmt.Printf("registry=error %v\n", err)
		return
	}
	defer resp.Body.Close()
	fmt.Printf("registry=%d\n", resp.StatusCode)
}
`

// TestComposeSandbox proves the Compose Landlock sandbox on a real kernel
// (COMPOSE-LANDLOCK-4): Compose and Buildx run under COMPOSE_SANDBOX=required
// through the real launcher, and the kernel, not the userspace input guard,
// refuses every file outside the stack directory.
func TestComposeSandbox(t *testing.T) {
	if os.Getenv(sandboxGateEnv) != "1" {
		t.Skipf("set %s=1 to run; the quality-integration sandbox job does", sandboxGateEnv)
	}
	abi, ok := sandbox.Probe()
	if !ok {
		t.Fatalf("Landlock is unavailable on kernel %s: the boundary this job proves can't be enforced here (needs Linux 5.13+ with landlock in the LSM list)", kernelRelease())
	}
	t.Logf("kernel %s, Landlock ABI %d", kernelRelease(), abi)
	if out, err := exec.Command("docker", "compose", "version").CombinedOutput(); err != nil {
		t.Fatalf("docker compose is required: %v\n%s", err, out)
	}
	if out, err := exec.Command("docker", "buildx", "version").CombinedOutput(); err != nil {
		t.Fatalf("docker buildx is required: %v\n%s", err, out)
	}

	self := filepath.Join(t.TempDir(), "portwing")
	sandboxGoBuild(t, moduleRoot(t), "-o", self, "./cmd/portwing")
	t.Cleanup(docker.SetComposeSandboxExecutableForTest(self))
	w := &sandboxWorld{self: self, secret: "PWMARKER-" + randHex(t)}
	w.sleepBin = buildFakeCompose(t, sandboxSleepSource, nil)
	w.contextURL = serveBuildContext(t)

	t.Run("denied", func(t *testing.T) {
		// The userspace guard is off for these, so a refusal is the kernel's.
		t.Cleanup(docker.DisableComposeGuardForTest())
		for _, r := range sandboxRoutes() {
			t.Run(r.name, func(t *testing.T) {
				c := w.newCase(t)
				c.expectAllowedTwin(r)
				img := c.image(r.name)
				rel, dir := c.stack(r.name, r.yaml, r.files, r.links, img)
				c.expectDenied(denial{rel: rel, dir: dir, img: img, probe: r.probe, noCreate: r.noCreate, build: r.build, compose: r.compose, keepFile: r.keepFile, closed: r.closed})
				c.containerEnvHasNoSecret()
			})
		}

		t.Run("case_alias", func(t *testing.T) {
			c := w.newCase(t)
			if !caseInsensitive(t, c.out) {
				t.Skip("the filesystem is case-sensitive, so a case alias of a path can't exist here; this case runs on a case-insensitive volume only")
			}
			// The twin names a file inside the stack through the same kind of
			// case alias, which the kernel allows: it judges the file, not the
			// spelling of its path.
			inRel := c.h.prefix + "-case-alias-in"
			inDir := filepath.Join(c.stacks, inRel)
			c.h.writeStack(c.stacks, inRel, sandboxService+"    env_file:\n      - \""+strings.ToUpper(inDir)+"/inner.env\"\n")
			writeTestFile(t, filepath.Join(inDir, "inner.env"), "PW_INNER=ok\n")
			if resp := c.execute("up", inRel, false, false); !resp.Success {
				t.Fatalf("up through a case alias of the stack's own file failed: %s\n%s", resp.Error, resp.Output)
			}
			if resp := c.execute("down", inRel, false, true); !resp.Success {
				t.Errorf("down through the case alias failed: %s\n%s", resp.Error, resp.Output)
			}

			alias := strings.ToUpper(c.out)
			rel, dir := c.stack("case_alias", sandboxService+"    env_file:\n      - \""+alias+"/marker.env\"\n", nil, nil, "")
			c.expectDenied(denial{rel: rel, dir: dir, compose: true})
		})

		t.Run("bind_mount_alias", func(t *testing.T) {
			c := w.newCase(t)
			alias := filepath.Join(c.out, "alias")
			if err := os.MkdirAll(alias, 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("sudo", "-n", "mount", "--bind", c.stacks, alias).CombinedOutput(); err != nil {
				t.Skipf("this runner doesn't allow a bind mount (sudo mount --bind): %v\n%s", err, out)
			}
			// Registered after the TempDir cleanups, so it runs before them.
			t.Cleanup(func() {
				if out, err := exec.Command("sudo", "-n", "umount", "-l", alias).CombinedOutput(); err != nil {
					t.Errorf("umount %s: %v\n%s", alias, err, out)
				}
			})

			// An env_file named through the alias of STACKS_DIR is the same
			// inode as one under the stack, so the kernel allows it (it judges
			// the file, not the spelling of its path).
			inRel := c.h.prefix + "-alias-in"
			inDir := c.h.writeStack(c.stacks, inRel,
				sandboxService+"    env_file:\n      - \""+filepath.Join(alias, inRel, "inner.env")+"\"\n")
			writeTestFile(t, filepath.Join(inDir, "inner.env"), "PW_INNER=ok\n")
			if resp := c.execute("up", inRel, false, false); !resp.Success {
				t.Fatalf("up through the STACKS_DIR alias failed: %s\n%s", resp.Error, resp.Output)
			}
			if cs := c.h.containersFor(inDir); len(cs) != 1 {
				t.Errorf("want 1 container for the alias stack, got %+v", cs)
			}
			if resp := c.execute("down", inRel, false, true); !resp.Success {
				t.Errorf("down through the alias failed: %s\n%s", resp.Error, resp.Output)
			}

			// The alias grants nothing beyond the stack's own directory: a sibling
			// stack reached through it is refused.
			siblingRel := c.h.prefix + "-sibling"
			writeTestFile(t, filepath.Join(c.stacks, siblingRel, "secret.env"), "PW_SECRET="+c.secret+"\n")
			sibling := filepath.Join(alias, siblingRel, "secret.env")
			rel, dir := c.stack("alias_sibling", sandboxService+"    env_file:\n      - \""+sibling+"\"\n", nil, nil, "")
			c.expectDenied(denial{rel: rel, dir: dir, probe: sibling, compose: true})
		})

		t.Run("bind_mount_self_alias", func(t *testing.T) {
			// A bind mount of STACKS_DIR inside STACKS_DIR is a stack path that
			// resolves to a path of its own, so comparing paths with the root
			// misses it. The sandbox can't help: the kernel judges the directory,
			// and a policy rooted at this "stack" would grant the whole stacks
			// directory, so the request has to be refused before Compose starts.
			c := w.newCase(t)
			self := filepath.Join(c.stacks, c.h.prefix+"-self")
			if err := os.MkdirAll(self, 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("sudo", "-n", "mount", "--bind", c.stacks, self).CombinedOutput(); err != nil {
				t.Skipf("this runner doesn't allow a bind mount (sudo mount --bind): %v\n%s", err, out)
			}
			// Registered after the case's cleanups, so it runs before them.
			t.Cleanup(func() {
				if out, err := exec.Command("sudo", "-n", "umount", "-l", self).CombinedOutput(); err != nil {
					t.Errorf("umount %s: %v\n%s", self, err, out)
				}
			})

			resp := c.execute("up", c.h.prefix+"-self", false, false)
			if resp.Success || !strings.Contains(resp.Error, "the stacks directory itself") {
				t.Fatalf("up on a bind mount of the stacks directory: want a refusal naming it, got success=%v error=%q\n%s", resp.Success, resp.Error, resp.Output)
			}
		})
	})

	t.Run("allowed", func(t *testing.T) {
		// The guard stays on: an in-stack project must pass it and the sandbox.
		inStack := func(t *testing.T, name string, classic bool) {
			c := w.newCase(t)
			img := c.image(name)
			additional := "      additional_contexts:\n        extra: ./extra\n"
			dockerfile := sandboxExtraDockerfile
			if classic {
				// The classic builder has no additional_contexts.
				additional = ""
				dockerfile = sandboxSimpleDockerfile
			}
			yaml := "include:\n  - ./inc.yaml\n" +
				"services:\n  web:\n    image: " + testImage + "\n" + sandboxStackYAMLTail + "    env_file:\n      - ./inner.env\n" +
				"  built:\n    image: " + img + "\n    build:\n      context: ./app\n" + additional + sandboxStackYAMLTail
			files := map[string]string{
				"inner.env":        "PW_INNER=ok\n",
				"inc.yaml":         "services:\n  inc:\n    image: " + testImage + "\n" + sandboxStackYAMLTail,
				"app/Dockerfile":   dockerfile,
				"app/ignore.real":  "# in-stack ignore file\n",
				"extra/marker.env": "PW_INNER=ok\n",
			}
			rel, dir := c.stack(name, yaml, files, nil, img)
			// A symlink that stays inside the stack is fine for the guard and the
			// kernel alike.
			if err := os.Symlink("ignore.real", filepath.Join(dir, "app", ".dockerignore")); err != nil {
				t.Fatal(err)
			}

			resp := c.execute("up", rel, true, false)
			t.Logf("up --build %s:\n%s", rel, resp.Output)
			if !resp.Success {
				t.Fatalf("in-stack up --build failed: %s\n%s", resp.Error, resp.Output)
			}
			cs := c.h.containersFor(dir)
			if len(cs) != 3 {
				t.Fatalf("want 3 running containers (web, built, inc), got %+v", cs)
			}
			for _, ct := range cs {
				if ct.State != "running" {
					t.Errorf("container %s is %s, want running", ct.ID, ct.State)
				}
			}
			var sawInner bool
			for _, ct := range cs {
				if strings.Contains(c.h.dockerQuiet("inspect", "--format", "{{json .Config.Env}}", ct.ID), "PW_INNER=ok") {
					sawInner = true
				}
			}
			if !sawInner {
				t.Errorf("no container got PW_INNER=ok from the in-stack env_file")
			}
			c.containerEnvHasNoSecret()
			if resp := c.execute("down", rel, false, true); !resp.Success {
				t.Errorf("down -v failed: %s\n%s", resp.Error, resp.Output)
			}
			if left := c.h.containersFor(dir); len(left) != 0 {
				t.Errorf("down -v left containers: %+v", left)
			}
		}
		t.Run("buildx", func(t *testing.T) { inStack(t, "inside_buildx", false) })
		t.Run("classic_builder", func(t *testing.T) {
			t.Setenv("DOCKER_BUILDKIT", "0")
			inStack(t, "inside_classic", true)
		})
	})

	t.Run("confined_load", func(t *testing.T) {
		// The guard stays ON. Its own project loading runs in a child under the
		// sandbox, so a relative include or extends that points outside the
		// stack is refused by the kernel before the file is opened: an inotify
		// watch on it sees no open. The control runs the same stack through the
		// in-process guard, where the agent opens the file before refusing it.
		routes := []struct{ name, yaml string }{
			{"include", "include:\n  - ../{{FILE}}\n" + sandboxService},
			{"extends", "services:\n  app:\n    extends:\n      file: ../{{FILE}}\n      service: x\n"},
		}
		for _, r := range routes {
			t.Run(r.name, func(t *testing.T) {
				c := w.newCase(t)
				file := c.h.prefix + "-outside-" + r.name + ".yaml"
				outside := filepath.Join(c.stacks, file)
				writeTestFile(t, outside, "services:\n  x:\n    image: "+testImage+"\n"+sandboxStackYAMLTail)
				rel, _ := c.stack("confined_"+r.name, strings.ReplaceAll(r.yaml, "{{FILE}}", file), nil, nil, "")
				watch := watchOpens(t, outside)

				resp := c.execute("up", rel, false, false)
				if resp.Success || !strings.Contains(resp.Error, "refusing compose input") || !strings.Contains(resp.Error, "outside the stack directory") {
					t.Fatalf("confined: want a refusal for a stack that reaches outside, got success=%v error=%q\n%s", resp.Success, resp.Error, resp.Output)
				}
				if got := watch.drain(); got.opens != 0 || got.accesses != 0 {
					t.Errorf("confined: the agent side opened or read %s (%d IN_OPEN, %d IN_ACCESS): the kernel must deny it first", outside, got.opens, got.accesses)
				}

			})
		}
	})

	t.Run("label_mode", func(t *testing.T) {
		// The guard stays ON. A stack it refuses is managed by its project
		// labels, with Compose still under the sandbox and run from the
		// operation's scratch directory.
		c := w.newCase(t)
		shared := c.h.prefix + "-shared.env"
		writeTestFile(t, filepath.Join(c.stacks, shared), "PW_SHARED=1\n")
		rel, dir := c.stack("label_mode", sandboxService+"    env_file:\n      - ../"+shared+"\n", nil, nil, "")
		// Deployed by plain Compose, as an earlier Portwing did.
		c.h.docker(dir, "compose", "--project-directory", dir, "up", "-d")

		if resp := c.execute("up", rel, false, false); resp.Success || resp.LabelMode || !strings.Contains(resp.Error, "refusing compose input") {
			t.Fatalf("up: want a refusal, got %+v", resp)
		}
		byLabel := func(op string) string {
			t.Helper()
			resp := c.execute(op, rel, false, false)
			t.Logf("%s %s:\n%s", op, rel, resp.Output)
			if !resp.Success || !resp.LabelMode {
				t.Fatalf("%s by label failed: %s\n%s", op, resp.Error, resp.Output)
			}
			if op != "ps" && !strings.HasPrefix(resp.Output, "compose input refused (") {
				t.Errorf("%s: no label-mode note:\n%s", op, resp.Output)
			}
			return resp.Output
		}
		wantState := func(state string) {
			t.Helper()
			cs := c.h.containersFor(dir)
			if len(cs) != 1 || cs[0].State != state {
				t.Fatalf("want one %s container, got %+v", state, cs)
			}
		}
		if out := byLabel("ps"); !strings.Contains(out, "app") {
			t.Errorf("ps by label does not show the service:\n%s", out)
		}
		byLabel("logs")
		byLabel("stop")
		wantState("exited")
		byLabel("start")
		wantState("running")
		byLabel("restart")
		wantState("running")
		byLabel("down")
		if left := c.h.containersFor(dir); len(left) != 0 {
			t.Errorf("down left containers: %+v", left)
		}
	})

	t.Run("recovery_guard", func(t *testing.T) {
		// A crash leaves an update's files all applied with the journal still
		// applying. Recovery runs the compose input guard before it keeps them,
		// and with COMPOSE_SANDBOX=required that guard loads the project in the
		// confined child. The manager that recovers is built with the sandbox
		// active, so the loader is the real Landlock-confined one.
		const (
			newYAML = "services:\n  app:\n    image: " + testImage + "\n    labels: [\"rev=new\"]\n" + sandboxStackYAMLTail
			ctrlOld = "# original\n" + sandboxService
		)
		// interrupted leaves an applying journal over a stack whose compose.yaml
		// is newCompose, and returns the stack, its directory, the stacks
		// directory and the state directory.
		interrupted := func(t *testing.T, newCompose func(outside string) string) (c *sandboxCase, rel, dir, state, outside string) {
			t.Helper()
			c = w.newCase(t)
			outside = filepath.Join(c.stacks, c.h.prefix+"-recovery-outside.yaml")
			writeTestFile(t, outside, "services:\n  x:\n    image: "+testImage+"\n"+sandboxStackYAMLTail)
			rel, dir = c.stack("recovery", ctrlOld, nil, nil, "")
			state = t.TempDir()
			writer := c.h.manager(c.stacks).WithTxnDir(state)
			files := map[string]string{"compose.yaml": newCompose(filepath.Base(outside)), "conf/extra.txt": "created\n"}
			if err := docker.InterruptComposeUpdateForTest(writer, rel, files); err != nil {
				t.Fatalf("applying the update: %v", err)
			}
			if got, err := docker.ComposeTxnJournalStateForTest(state); err != nil || got != "applying" {
				t.Fatalf("journal state = %q, %v, want applying", got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "conf", "extra.txt")); err != nil {
				t.Fatalf("the update was not applied: %v", err)
			}
			return c, rel, dir, state, outside
		}
		// recover is a manager with the sandbox required and active, as the
		// agent runs, scanning the state directory. Its logs are captured.
		recoverWith := func(t *testing.T, c *sandboxCase, state string) (*docker.ComposeManager, *bytes.Buffer) {
			t.Helper()
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			cm := c.h.manager(c.stacks).WithSandbox(docker.ComposeSandboxRequired)
			if info, _ := cm.SandboxInfo(); !info.Active {
				t.Fatalf("the Compose sandbox is not active under COMPOSE_SANDBOX=required: %+v", info)
			}
			return cm.WithTxnDir(state), &logs
		}
		readFile := func(t *testing.T, path string) string {
			t.Helper()
			b, err := os.ReadFile(path)
			if err != nil {
				return "<missing>"
			}
			return string(b)
		}

		t.Run("accepted_rolls_forward", func(t *testing.T) {
			c, _, dir, state, _ := interrupted(t, func(string) string { return newYAML })
			_, logs := recoverWith(t, c, state)
			if got := readFile(t, filepath.Join(dir, "compose.yaml")); got != newYAML {
				t.Fatalf("compose.yaml = %q, want the applied revision kept\n%s", got, logs)
			}
			if got := readFile(t, filepath.Join(dir, "conf", "extra.txt")); got != "created\n" {
				t.Fatalf("conf/extra.txt = %q, want it kept\n%s", got, logs)
			}
			if got, err := docker.ComposeTxnJournalStateForTest(state); err != nil || got != "" {
				t.Fatalf("journal state = %q, %v, want the journal resolved\n%s", got, err, logs)
			}
			if !strings.Contains(logs.String(), "kept as they are") || strings.Contains(logs.String(), "refused by the compose input guard") {
				t.Fatalf("want the revision reported as kept:\n%s", logs)
			}
		})

		t.Run("refused_restores", func(t *testing.T) {
			c, _, dir, state, outside := interrupted(t, func(base string) string {
				return "include:\n  - ../" + base + "\n" + sandboxService
			})
			watch := watchOpens(t, outside)
			_, logs := recoverWith(t, c, state)
			if got := readFile(t, filepath.Join(dir, "compose.yaml")); got != ctrlOld {
				t.Fatalf("compose.yaml = %q, want the original restored\n%s", got, logs)
			}
			if _, err := os.Stat(filepath.Join(dir, "conf", "extra.txt")); err == nil {
				t.Fatalf("conf/extra.txt still exists, want the created file removed\n%s", logs)
			}
			if got, err := docker.ComposeTxnJournalStateForTest(state); err != nil || got != "" {
				t.Fatalf("journal state = %q, %v, want the journal resolved\n%s", got, err, logs)
			}
			if !strings.Contains(logs.String(), "refused by the compose input guard") || !strings.Contains(logs.String(), "outside the stack directory") {
				t.Fatalf("want the refusal logged:\n%s", logs)
			}
			// The refusal came from the confined child: the kernel denied the
			// include before the agent side opened it.
			if got := watch.drain(); got.opens != 0 || got.accesses != 0 {
				t.Errorf("the agent side opened or read %s (%d IN_OPEN, %d IN_ACCESS): the confined loader must refuse first", outside, got.opens, got.accesses)
			}
		})

		t.Run("loader_failure_stays_pending", func(t *testing.T) {
			c, _, dir, state, _ := interrupted(t, func(string) string { return newYAML })
			// The sandbox launches this in place of portwing, and it exits 1 for
			// compose-load: the loader fails without judging the files.
			failing, err := exec.LookPath("false")
			if err != nil {
				t.Fatalf("no false(1) to stand in for a failing loader: %v", err)
			}
			failing, err = filepath.Abs(failing)
			if err != nil {
				t.Fatal(err)
			}
			restore := docker.SetComposeSandboxExecutableForTest(failing)
			_, logs := recoverWith(t, c, state)
			restore()
			if got, err := docker.ComposeTxnJournalStateForTest(state); err != nil || got != "applying" {
				t.Fatalf("journal state = %q, %v, want it still applying\n%s", got, err, logs)
			}
			if got := readFile(t, filepath.Join(dir, "compose.yaml")); got != newYAML {
				t.Fatalf("compose.yaml = %q, want the files left as they are\n%s", got, logs)
			}
			if strings.Contains(logs.String(), "refused by the compose input guard") {
				t.Fatalf("a failed loader was reported as a refusal:\n%s", logs)
			}
		})
	})

	t.Run("proc_environ", func(t *testing.T) {
		// The agent's environment holds its secrets. The unsandboxed test
		// process can read it, the sandboxed Compose can't.
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(os.Getpid()) + "/environ"); err != nil || len(b) == 0 {
			t.Fatalf("the control read of this process's environ failed: %v", err)
		}
		fake := buildFakeCompose(t, fakeProcSource, map[string]string{"@PID@": strconv.Itoa(os.Getpid())})
		out := runFakeCompose(t, fake)
		for _, want := range []string{
			"/proc/" + strconv.Itoa(os.Getpid()) + "/environ=denied",
			"/proc/self/environ=denied",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("socket_and_network", func(t *testing.T) {
		h := newComposeHarness(t)
		fake := buildFakeCompose(t, fakeNetSource, map[string]string{"@SOCK@": h.socket})
		out := runFakeCompose(t, fake)
		for _, want := range []string{"socket=ok", "registry=401"} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q (the daemon socket and registry network must stay reachable):\n%s", want, out)
			}
		}

		// The real Compose, sandboxed, pulls a public image through the daemon.
		c := w.newCase(t)
		h.dockerQuiet("rmi", "-f", sandboxPullImage)
		rel, _ := c.stack("pull", "services:\n  hello:\n    image: "+sandboxPullImage+"\n", nil, nil, "")
		resp := c.execute("pull", rel, false, false)
		t.Logf("pull %s:\n%s", rel, resp.Output)
		if !resp.Success {
			t.Fatalf("sandboxed pull failed: %s\n%s", resp.Error, resp.Output)
		}
		if err := h.dockerCommand("image", "inspect", sandboxPullImage).Run(); err != nil {
			t.Errorf("%s is not present after the pull: %v", sandboxPullImage, err)
		}
		t.Cleanup(func() { h.dockerQuiet("rmi", "-f", sandboxPullImage) })
	})
}

// openWatch is an inotify watch on one file that counts how often it was opened
// or read.
type openWatch struct {
	t  *testing.T
	fd int
}

type openCounts struct{ opens, accesses int }

// watchOpens watches path for IN_OPEN and IN_ACCESS. The descriptor is
// non-blocking, so drain reads whatever is queued now: the kernel queues an
// event before open returns, so after Execute returns there is nothing left to
// wait for.
func watchOpens(t *testing.T, path string) *openWatch {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("inotify_init1: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_ACCESS); err != nil {
		t.Fatalf("inotify_add_watch %s: %v", path, err)
	}
	return &openWatch{t: t, fd: fd}
}

func (w *openWatch) drain() openCounts {
	w.t.Helper()
	var c openCounts
	buf := make([]byte, 4096)
	for {
		n, err := unix.Read(w.fd, buf)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) {
				return c
			}
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.t.Fatalf("reading the inotify descriptor: %v", err)
		}
		// Each event is a 16-byte header (wd, mask, cookie, len) and len bytes of name.
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			mask := binary.NativeEndian.Uint32(buf[off+4:])
			nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
			if mask&unix.IN_OPEN != 0 {
				c.opens++
			}
			if mask&unix.IN_ACCESS != 0 {
				c.accesses++
			}
			off += unix.SizeofInotifyEvent + nameLen
		}
	}
}

// runFakeCompose runs the fake Compose at bin as the manager's Compose, through
// the real launcher under COMPOSE_SANDBOX=required, and returns its output.
func runFakeCompose(t *testing.T, bin string) string {
	t.Helper()
	h := newComposeHarness(t)
	stacks, _ := h.stacksDir(false)
	rel := h.prefix + "-fake"
	h.writeStack(stacks, rel, "services: {}\n")
	client, err := docker.NewClient(h.socket, 30)
	if err != nil {
		t.Fatalf("docker.NewClient: %v", err)
	}
	cm := docker.NewComposeManagerForTest(stacks, client.GetAPIVersion(), h.socket, bin).WithSandbox(docker.ComposeSandboxRequired)
	if info, _ := cm.SandboxInfo(); !info.Active {
		t.Fatalf("the Compose sandbox is not active under COMPOSE_SANDBOX=required: %+v", info)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	resp, err := cm.Execute(ctx, docker.ComposeRequest{Operation: "up", StackName: rel, StackDir: rel})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !resp.Success {
		t.Fatalf("fake compose failed: %s\n%s", resp.Error, resp.Output)
	}
	t.Logf("fake compose output:\n%s", resp.Output)
	return resp.Output
}

// caseInsensitive reports whether dir is on a case-insensitive filesystem.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "CaseProbe")
	writeTestFile(t, probe, "x")
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err == nil
}
