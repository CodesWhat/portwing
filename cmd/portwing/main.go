// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	"github.com/codeswhat/portwing/internal/banner"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/edge"
	"github.com/codeswhat/portwing/internal/generic"
	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/protocol"
	"github.com/codeswhat/portwing/internal/server"
)

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// signalsReady fires once run() has registered its signal handlers. Tests use it
// to avoid sending SIGTERM before the handler exists.
var signalsReady = func() {}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) >= 2 && args[1] == "healthcheck" {
		if err := runHealthcheck(); err != nil {
			fmt.Fprintf(stderr, "portwing healthcheck: %v\n", err)
			return 1
		}
		return 0
	}

	if len(args) >= 2 && args[1] == "compose-exec" {
		return runComposeExec(args[2:], composeExecPolicyFile, composeExecStatusFD, stderr)
	}

	if len(args) >= 2 && args[1] == "compose-load" {
		return runComposeLoad(args[2:], stdin, stdout, stderr, composeLoadEnv())
	}

	if len(args) >= 2 && args[1] == "hash-token" {
		return runHashToken(stdin, stdout, stderr)
	}

	if len(args) >= 2 && args[1] == "keygen" {
		return runKeygen(args[2:], stdout, stderr)
	}

	if len(args) >= 2 && args[1] == "signature-lock" {
		return runSignatureLock(args[2:], stdout, stderr)
	}

	if len(args) >= 2 && (args[1] == "version" || args[1] == "--version" || args[1] == "-V") {
		fmt.Fprintln(stdout, protocol.AgentVersion)
		return 0
	}

	if len(args) >= 2 && (args[1] == "--help" || args[1] == "-h") {
		printUsage(stdout)
		return 0
	}

	if len(args) >= 2 && strings.HasPrefix(args[1], "-") {
		fmt.Fprintf(stderr, "portwing: unrecognized flag %q\n\n", args[1])
		printUsage(stderr)
		return 1
	}

	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		return 1
	}

	banner.Render(stderr, banner.Info{
		Version: protocol.AgentVersion,
		Mode:    modeString(cfg),
		Adapter: cfg.Adapter,
	})

	applog.SetupLogger(cfg.LogLevel)

	slog.Info("starting portwing", "version", protocol.AgentVersion, "mode", modeString(cfg))

	dockerClient, err := docker.NewClient(cfg.DockerSocket, cfg.RequestTimeout)
	if err != nil {
		slog.Error("failed to create docker client", "error", err)
		return 1
	}

	version, err := dockerClient.GetVersion(context.Background())
	if err != nil {
		slog.Error("failed to connect to docker", "error", err)
		return 1
	}
	slog.Info("connected to docker", "version", version)

	// Select adapter.
	a := selectAdapter(cfg, dockerClient)
	slog.Info("adapter selected", "adapter", a.Name())
	logDisabledCapabilities(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	signalsReady()

	stop := func() {
		slog.Info("shutting down...")
		if drainer, ok := a.(eventDrainer); ok {
			drainBeforeShutdown(ctx, drainer)
		}
		cancel()
	}

	if cfg.IsEdgeMode() {
		slog.Info("starting in edge mode", "url", applog.RedactURL(cfg.DrydockURL))
		auditor, auditClose, err := audit.New(cfg.AuditLog, cfg.AuditBufferSize)
		if err != nil {
			slog.Error("failed to open audit log", "error", err)
			return 1
		}
		defer auditClose()
		edgeClient := edge.NewClient(cfg, dockerClient, a, auditor)
		go func() {
			select {
			case <-sigCh:
				stop()
			case <-ctx.Done():
			}
		}()
		if err := edgeClient.Run(ctx); err != nil && ctx.Err() == nil {
			slog.Error("edge client error", "error", applog.SanitizeURLError(err))
			return 1
		}
	} else {
		slog.Info("starting in standard mode", "address", config.ListenAddress(cfg.BindAddress, cfg.Port))
		srv, err := server.NewServer(cfg, dockerClient, a)
		if err != nil {
			slog.Error("failed to create server", "error", err)
			return 1
		}
		// shutdownDone is closed once the signal-triggered Shutdown call
		// returns (drained or timed out). ListenAndServe unblocks the
		// instant Shutdown closes the listener, well before in-flight
		// handlers finish, so run() must join this channel rather than
		// returning as soon as ListenAndServe does — otherwise main()'s
		// os.Exit races ahead of active handlers (e.g. a compose deploy)
		// and cuts them off mid-request.
		shutdownDone := make(chan struct{})
		go func() {
			defer close(shutdownDone)
			// ctx is also cancelled when ListenAndServe fails below, so this
			// goroutine still stops the server's background pollers and
			// event stream instead of leaving them running.
			select {
			case <-sigCh:
				stop()
			case <-ctx.Done():
			}
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer shutdownCancel()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				slog.Warn("server shutdown error", "error", err)
			}
		}()
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			// ListenAndServe starts the container poller and event stream
			// before it binds, so a bind failure leaves them running. Stop
			// them through the same Shutdown path and wait for it.
			cancel()
			<-shutdownDone
			return 1
		}
		// A nil or ErrServerClosed result only happens once Shutdown has
		// closed the listener, i.e. after the signal fired, so this always
		// completes; it just waits for the drain (or its timeout) too.
		<-shutdownDone
	}

	slog.Info("portwing stopped")
	return 0
}

// printUsage writes top-level CLI usage to w. Portwing is configured
// entirely through environment variables rather than flags; see
// docs/content/docs/current/configuration.mdx for the full reference.
func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: portwing [command]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "With no command, portwing starts the agent, configured entirely through")
	fmt.Fprintln(w, "environment variables (PORT, TOKEN, DRYDOCK_URL, ...). See")
	fmt.Fprintln(w, "https://portwing.codeswhat.com/docs/configuration for the full reference.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  healthcheck     probe the local health endpoint")
	fmt.Fprintln(w, "  hash-token      hash a token from stdin for use as TOKEN_HASH")
	fmt.Fprintln(w, "  keygen          generate an Ed25519 keypair for AUTHORIZED_KEYS or PRIVATE_KEY_FILE")
	fmt.Fprintln(w, "  signature-lock  list or clear per-key v3 downgrade locks")
	fmt.Fprintln(w, "  version         print the agent version")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags:")
	fmt.Fprintln(w, "  -h, --help        show this help message")
	fmt.Fprintln(w, "  -V, --version     print the agent version")
}

// logDisabledCapabilities logs one INFO line naming the capabilities
// DISABLE_EXEC and DISABLE_COMPOSE switched off, and nothing when none are.
func logDisabledCapabilities(cfg *config.Config) {
	if disabled := cfg.DisabledCapabilities(); len(disabled) > 0 {
		slog.Info("capabilities disabled by configuration", "disabled", strings.Join(disabled, ","))
	}
}

type eventDrainer interface{ DrainEvents(context.Context) error }

func drainBeforeShutdown(ctx context.Context, drainer eventDrainer) {
	// Allow one full three-second inspect plus time for dispatch.
	drainCtx, finish := context.WithTimeout(ctx, 4*time.Second)
	defer finish()
	if err := drainer.DrainEvents(drainCtx); err != nil {
		slog.Warn("container events still pending at shutdown", "error", err)
	}
}

func selectAdapter(cfg *config.Config, dockerClient *docker.Client) adapter.Adapter {
	info := drydock.AgentInfo{
		LogLevel:     cfg.LogLevel,
		PollInterval: (time.Duration(cfg.DDPollInterval) * time.Second).String(),

		DisabledCapabilities: cfg.DisabledCapabilities(),
	}
	switch cfg.Adapter {
	case "generic":
		return generic.New(dockerClient, cfg.AgentName)
	case "drydock":
		return drydock.NewAdapter(dockerClient, cfg.AgentName, info)
	default:
		slog.Warn("unknown adapter, falling back to drydock", "adapter", cfg.Adapter)
		return drydock.NewAdapter(dockerClient, cfg.AgentName, info)
	}
}

func modeString(cfg *config.Config) string {
	if cfg.IsEdgeMode() {
		return "edge"
	}
	return "standard"
}

// runKeygen generates an Ed25519 keypair and prints the private key in PKCS#8
// PEM format and the authorized_keys line to stdout. Prompts are written to
// stderr so stdout output is unambiguous and pipe-friendly.
//
// Usage:
//
//	portwing keygen [-comment <text>]
//	portwing keygen -pub-from <private.pem> [-comment <text>]
func runKeygen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	comment := fs.String("comment", "", "Comment to embed in the authorized_keys line (optional)")
	pubFrom := fs.String("pub-from", "", "Re-derive the authorized_keys line from an existing private key PEM file")

	// Print usage to stderr.
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: portwing keygen [-comment <text>]")
		fmt.Fprintln(stderr, "       portwing keygen -pub-from <private.pem> [-comment <text>]")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Generates an Ed25519 keypair for use with AUTHORIZED_KEYS authentication.")
		fmt.Fprintln(stderr, "The private key (PEM PKCS#8) and authorized_keys line are written to stdout.")
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 1
	}

	if *pubFrom != "" {
		// Re-derive the authorized_keys line from an existing private key.
		priv, err := auth.LoadPrivateKey(*pubFrom)
		if err != nil {
			fmt.Fprintf(stderr, "keygen: %v\n", err)
			return 1
		}
		pub := priv.Public().(ed25519.PublicKey)
		line := auth.AuthorizedKeyLine(pub, *comment)
		fmt.Fprintln(stderr, "# authorized_keys line (add to AUTHORIZED_KEYS file on agent host):")
		fmt.Fprintln(stdout, line)
		return 0
	}

	// Generate a new keypair.
	fmt.Fprintln(stderr, "Generating Ed25519 keypair...")
	privPEM, authKeyLine, err := auth.GenerateKeyPair(*comment)
	if err != nil {
		fmt.Fprintf(stderr, "keygen: %v\n", err)
		return 1
	}

	fmt.Fprintln(stderr, "# Private key (PKCS#8 PEM). Store it securely and set it as PRIVATE_KEY_FILE on the client:")
	fmt.Fprint(stdout, string(privPEM))
	fmt.Fprintln(stderr, "# authorized_keys line. Add it to the AUTHORIZED_KEYS file on the agent host:")
	fmt.Fprintln(stdout, authKeyLine)
	return 0
}

// errNoInput is returned by readLine when the input ends before a line does.
var errNoInput = errors.New("no input provided")

// errTerminalInput is returned where hash-token can't turn terminal echo off.
var errTerminalInput = errors.New(`hash-token reads the credential from a pipe on this platform: printf '%s' "$TOKEN" | portwing hash-token`)

// readLine reads one line from r.
func readLine(r io.Reader) (string, error) {
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", err
		}
		return "", errNoInput
	}
	return scanner.Text(), nil
}

// runHashToken reads a token from stdin, hashes it with Argon2id, and prints
// the resulting PHC string. The result can be stored as TOKEN_HASH. On a
// terminal the token is read with echo off; piped input is read as is.
func runHashToken(stdin io.Reader, stdout, stderr io.Writer) int {
	const prompt = "Enter token: "
	var (
		line string
		err  error
	)
	if f, ok := stdin.(*os.File); ok && isCharDevice(f) {
		// The prompt is printed once echo is off, not before.
		line, err = readSecretLine(f, stderr, prompt)
	} else {
		fmt.Fprint(stderr, prompt)
		line, err = readLine(stdin)
	}
	if err != nil {
		switch {
		case errors.Is(err, errNoInput):
			fmt.Fprintln(stderr, "no input provided")
		case errors.Is(err, errTerminalInput):
			fmt.Fprintln(stderr, err)
		default:
			fmt.Fprintf(stderr, "error reading input: %v\n", err)
		}
		return 1
	}
	token := strings.TrimSpace(line)
	if token == "" {
		fmt.Fprintln(stderr, "token must not be empty")
		return 1
	}
	phc, err := server.HashToken(token)
	if err != nil {
		fmt.Fprintf(stderr, "hash-token: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, phc)
	return 0
}

// isCharDevice reports whether f is a character device, which is what a
// terminal looks like to Stat. A pipe or regular file is not.
func isCharDevice(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
