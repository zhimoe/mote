package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/zhimoe/mote/internal/config"
	"github.com/zhimoe/mote/internal/core/runtime"
	"github.com/zhimoe/mote/internal/mcp"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/transport/acp"
	"github.com/zhimoe/mote/internal/transport/headless"
	"github.com/zhimoe/mote/internal/transport/httpapi"
	"github.com/zhimoe/mote/internal/transport/rpc"
	"github.com/zhimoe/mote/internal/transport/tui"
	"github.com/zhimoe/mote/internal/version"
	"github.com/zhimoe/mote/internal/workspace"
)

const Version = version.Version

// Run is the main CLI dispatcher for `mote`.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) == 0 {
		return runTUIContext(nil, stdout, stderr)
	}

	switch args[0] {
	case "-h", "--help", "help":
		printHelp(stdout)
		return 0
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "mote %s\n", Version)
		return 0
	case "login":
		if err := runLogin(args[1:], stdin, stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "login error: %v\n", err)
			return 1
		}
		return 0
	case "auth":
		if len(args) >= 2 && args[1] == "login" {
			if err := runLogin(args[2:], stdin, stdout, stderr); err != nil {
				fmt.Fprintf(stderr, "login error: %v\n", err)
				return 1
			}
			return 0
		}
		if len(args) >= 2 && args[1] == "logout" {
			if len(args) < 3 {
				fmt.Fprintln(stderr, "usage: mote auth logout <provider>")
				return 2
			}
			removed, err := config.RemoveProviderLogin(args[2])
			if err != nil {
				fmt.Fprintf(stderr, "logout error: %v\n", err)
				return 1
			}
			if removed {
				fmt.Fprintf(stdout, "Removed stored API key for %q\n", args[2])
			} else {
				fmt.Fprintf(stdout, "No stored API key for %q\n", args[2])
			}
			return 0
		}
		fmt.Fprintln(stderr, "usage: mote auth login|logout [options]")
		return 2
	case "tui":
		return runTUIContext(args[1:], stdout, stderr)
	case "run", "exec":
		return runHeadless(ctx, args[1:], stdin, stdout, stderr)
	case "-p", "--print", "-print":
		return runHeadless(ctx, args, stdin, stdout, stderr)
	case "serve":
		return runServe(ctx, args[1:], stdin, stdout, stderr)
	case "rpc":
		return runRPC(ctx, args[1:], stdin, stdout, stderr)
	case "acp":
		return runACP(ctx, args[1:], stdin, stdout, stderr)
	case "browser":
		if len(args) < 2 || len(args) > 3 {
			fmt.Fprintln(stderr, "usage: mote browser status|login [URL]|preview [PAGE_ID]|stop|clear PROFILE_PATH")
			return 2
		}
		arg := ""
		if len(args) == 3 {
			arg = args[2]
		}
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		status, err := runtime.BrowserControl(c, args[1], arg)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		data, _ := json.Marshal(status)
		fmt.Fprintln(stdout, string(data))
		return 0
	case "doctor":
		return runDoctor(ctx, args[1:], stdout, stderr)
	case "trust":
		ws, _ := os.Getwd()
		if len(args) > 1 {
			ws = args[1]
		}
		if err := security.TrustWorkspace(ws); err != nil {
			fmt.Fprintf(stderr, "trust error: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "✓ Trusted workspace: %s\n", ws)
		return 0
	case "sessions":
		return runSessions(ctx, args[1:], stdout, stderr)
	case "audit":
		return runAudit(ctx, args[1:], stdout, stderr)
	case "mcp":
		return runMCP(ctx, args[1:], stdout, stderr)
	case "skills", "plugins":
		return runInspect(ctx, args[0], args[1:], stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "-") && isHeadlessInvocation(args) {
			return runHeadless(ctx, args, stdin, stdout, stderr)
		}
		return runTUIContext(args, stdout, stderr)
	}
}

// runTUIContext keeps TUI Ctrl+C inside the TUI (the program translates
// os.Interrupt into the Ctrl+C key) and still honors SIGTERM on Unix.
func runTUIContext(args []string, stdout, stderr io.Writer) int {
	var (
		ctx  context.Context
		stop context.CancelFunc
	)
	if goruntime.GOOS == "windows" {
		ctx, stop = context.WithCancel(context.Background())
	} else {
		ctx, stop = signal.NotifyContext(context.Background(), syscall.SIGTERM)
	}
	defer stop()
	return runTUI(ctx, args, stdout, stderr)
}

func isHeadlessInvocation(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "-p", "--print", "-print", "--goal", "-goal", "--verify", "-verify",
			"--prompt", "-prompt",
			"--json", "-json",
			"--image", "-image",
			"--output-format", "-output-format",
			"--output-file", "-output-file",
			"--output-schema", "-output-schema":
			return true
		}
	}
	return false
}

type commonFlags struct {
	workspace    string
	configPath   string
	provider     string
	model        string
	approval     string
	sandboxMode  string
	noNet        bool
	noSession    bool
	noMCP        bool
	trustProject bool
}

func bindCommonFlags(fs *flag.FlagSet) *commonFlags {
	c := &commonFlags{}
	fs.StringVar(&c.workspace, "workspace", "", "Workspace directory (default cwd)")
	fs.StringVar(&c.configPath, "config", "", "Config file path")
	fs.StringVar(&c.provider, "provider", "", "Provider override (deepseek|openai|anthropic)")
	fs.StringVar(&c.model, "model", "", "Model override")
	fs.StringVar(&c.approval, "approval", "", "Approval mode (auto|yolo; plan is read-only)")
	fs.StringVar(&c.sandboxMode, "sandbox", "", "OS sandbox mode (off|workspace-write|read-only)")
	fs.BoolVar(&c.noNet, "no-net", false, "Disable network inside OS sandbox")
	fs.BoolVar(&c.noSession, "no-session", false, "Use ephemeral in-memory session store")
	fs.BoolVar(&c.noMCP, "no-mcp", false, "Disable MCP servers")
	fs.BoolVar(&c.trustProject, "trust", false, "Trust project-local .mote config/plugins")
	return c
}

func (c *commonFlags) toRuntimeOptions() runtime.Options {
	return runtime.Options{
		Workspace:     c.workspace,
		ConfigPath:    c.configPath,
		Provider:      c.provider,
		Model:         c.model,
		ApprovalMode:  c.approval,
		SandboxMode:   c.sandboxMode,
		NoNetwork:     c.noNet,
		InMemoryStore: c.noSession,
		DisableMCP:    c.noMCP,
		TrustProject:  c.trustProject,
	}
}

func runTUI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	parsed, err := parseTUIArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	if parsed.Help {
		printTUIHelp(stdout)
		return 0
	}
	tuiOpts := parsed.toRuntimeOptions()
	tuiOpts.AutoProvisionEnv = true
	rt, err := runtime.New(ctx, tuiOpts)
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	if err := tui.RunWithOptions(ctx, rt, tui.Options{
		SessionID:     parsed.SessionID,
		Approval:      parsed.approval,
		InitialPrompt: parsed.prompt(),
	}); err != nil {
		fmt.Fprintf(stderr, "tui error: %v\n", err)
		return 1
	}
	return 0
}

func runHeadless(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	parsed, err := parseHeadlessArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	if parsed.Help {
		printHeadlessHelp(stdout)
		return 0
	}

	prompt := strings.TrimSpace(strings.Join(parsed.Positional, " "))
	if prompt == "" {
		if stdinIsTerminal(stdin) {
			fmt.Fprintln(stderr, "error: prompt is required (pass a positional prompt or pipe stdin)")
			return 2
		}
		const maxPrompt = 2 << 20
		data, err := io.ReadAll(io.LimitReader(stdin, maxPrompt+1))
		if err != nil {
			fmt.Fprintf(stderr, "error reading stdin: %v\n", err)
			return 1
		}
		if len(data) > maxPrompt {
			fmt.Fprintln(stderr, "error: stdin prompt exceeds 2 MiB")
			return 2
		}
		prompt = strings.TrimSpace(string(data))
	}
	if prompt == "" {
		fmt.Fprintln(stderr, "error: prompt is required (pass a positional prompt or pipe stdin)")
		return 2
	}

	headlessOpts := parsed.toRuntimeOptions()
	headlessOpts.AutoProvisionEnv = true
	rt, err := runtime.New(ctx, headlessOpts)
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	images, err := loadHeadlessImages(rt.Config.Workspace, parsed.Images)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	outputFormat := parsed.OutputFormat
	if parsed.JSON {
		outputFormat = "json"
	}
	_, err = headless.Run(ctx, rt, headless.Options{
		SessionID:    parsed.SessionID,
		ApprovalMode: parsed.approval,
		Prompt:       prompt,
		Images:       images,
		OutputFormat: outputFormat,
		OutputFile:   parsed.OutputFile,
		OutputSchema: parsed.OutputSchema, Goal: parsed.Goal, Verify: parsed.Verify,
		ShowThoughts: rt.Config.ShowThoughts,
		Stdin:        stdin,
		Stdout:       stdout,
		Stderr:       stderr,
	})
	if err != nil {
		if ctx.Err() != nil {
			return 130
		}
		fmt.Fprintf(stderr, "run error: %v\n", err)
		return 1
	}
	return 0
}

func loadHeadlessImages(workspaceDir string, paths []string) ([]protocol.ImageAttachment, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > 4 {
		return nil, fmt.Errorf("at most 4 --image attachments are supported")
	}
	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	out := make([]protocol.ImageAttachment, 0, len(paths))
	var total int
	for _, path := range paths {
		rel, err := workspace.Relative(workspaceDir, path)
		if err != nil {
			return nil, fmt.Errorf("image %q: %w", path, err)
		}
		img, err := workspace.Read(root, rel)
		if err != nil {
			return nil, fmt.Errorf("image %q: %w", path, err)
		}
		if !img.Exists {
			return nil, fmt.Errorf("image %q: not found in workspace", path)
		}
		mime := http.DetectContentType(img.Data)
		switch mime {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return nil, fmt.Errorf("image %q: unsupported type %s", path, mime)
		}
		total += len(img.Data)
		if total > 20<<20 {
			return nil, fmt.Errorf("image attachments exceed 20 MiB")
		}
		out = append(out, protocol.ImageAttachment{MIMEType: mime, Data: base64.StdEncoding.EncodeToString(img.Data), Path: filepath.ToSlash(rel)})
	}
	return out, nil
}

func printHeadlessHelp(w io.Writer) {
	fmt.Fprint(w, `Usage:
  mote -p "prompt" [flags]
  mote --print "prompt" [flags]
  mote --goal [--verify "command"] "objective"
  mote run [flags] "prompt"

The prompt is positional. If it is omitted, mote reads stdin (bounded to 2 MiB).
--prompt and -p=... are not supported.

Flags:
  --workspace DIR          Workspace directory (default cwd)
  --config FILE            Config file path
  --provider NAME          Provider override
  --model NAME             Model override
  --approval MODE          auto | yolo (plan is read-only)
  --sandbox MODE           off | workspace-write | read-only
  --no-net                 Disable network inside OS sandbox
  --no-session             Use an ephemeral in-memory session store
  --no-mcp                 Disable MCP servers
  --trust                  Trust project-local .mote config/plugins
  --session ID             Session ID
  --goal                   Run autonomous multi-cycle goal mode
  --verify CMD             Verification command for goal mode (or "auto")
  --image FILE             Attach a workspace PNG/JPEG/GIF/WebP (repeatable, max 4)
  --json                   Alias for --output-format json
  --output-format FORMAT   text | json | stream-json
  --output-file FILE       Write final output atomically
  --output-schema SCHEMA   JSON Schema path or inline JSON
`)
}

func runServe(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	host := fs.String("host", "", "Bind host (default 127.0.0.1)")
	port := fs.Int("port", 0, "Bind port (default 4096; pass --port 0 for an ephemeral port)")
	token := fs.String("token", "", "Bearer auth token (auto-generated if binding non-loopback)")
	uploadLimit := fs.Int("max-upload-bytes", 0, "Override the file upload limit (0 uses configuration)")
	enableFiles := fs.Bool("files", false, "Enable authenticated session uploads and artifact publishing")
	noWeb := fs.Bool("no-web", false, "Disable embedded Web Terminal UI")
	printReady := fs.Bool("print-ready", false, "Write one JSON ready line to stdout after listening")
	exitOnStdinClose := fs.Bool("exit-on-stdin-close", false, "Shut down gracefully when stdin reaches EOF")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	portSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portSet = true
		}
	})

	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()
	if *exitOnStdinClose && stdin != nil {
		go func() {
			_, _ = io.Copy(io.Discard, stdin)
			serveCancel()
		}()
	}

	opts := cf.toRuntimeOptions()
	opts.EnableFiles = *enableFiles
	opts.MaxUploadBytes = *uploadLimit
	opts.AutoProvisionEnv = true
	rt, err := runtime.New(serveCtx, opts)
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()

	bindHost := cmp.Or(strings.TrimSpace(*host), strings.TrimSpace(rt.Config.Server.Host), "127.0.0.1")
	bindPort := *port
	if !portSet {
		bindPort = cmp.Or(rt.Config.Server.Port, 4096)
	}
	authToken, generated, err := resolveServeAuthToken(bindHost, *token, os.Getenv("MOTE_SERVE_TOKEN"), rt.Config.Server.BearerToken)
	if err != nil {
		fmt.Fprintf(stderr, "serve auth error: %v\n", err)
		return 1
	}

	if *enableFiles && (generated || authToken == "") {
		fmt.Fprintln(stderr, "--files requires an explicit server token (set MOTE_SERVE_TOKEN)")
		return 2
	}
	// A second worker cannot route approvals or cancellation to the first.
	// The kernel releases this advisory lock even on abnormal process exit.
	if !opts.InMemoryStore {
		db, err := filepath.EvalSymlinks(rt.Config.SessionDB)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		ws, err := filepath.EvalSymlinks(rt.Config.Workspace)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		wsKey := ws
		if goruntime.GOOS == "windows" {
			wsKey = strings.ToLower(ws)
		}
		lock := flock.New(fmt.Sprintf("%s.%x.serve.lock", db, sha256.Sum256([]byte(wsKey))))
		locked, err := lock.TryLock()
		if err != nil {
			fmt.Fprintf(stderr, "serve lock: %v\n", err)
			return 1
		}
		if !locked {
			fmt.Fprintln(stderr, "another mote serve process owns this workspace and database")
			return 1
		}
		defer lock.Close()
	}
	apiSrv := httpapi.NewServerWithLogger(rt, authToken, !*noWeb && rt.Config.Server.EnableWebUI, slog.New(slog.NewJSONHandler(stderr, nil)))
	addr := net.JoinHostPort(bindHost, fmt.Sprintf("%d", bindPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(stderr, "serve error: %v\n", err)
		return 1
	}
	actualURL := fmt.Sprintf("http://%s", ln.Addr().String())
	httpSrv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	shutdownDone := make(chan struct{})
	stopShutdown := context.AfterFunc(serveCtx, func() {
		defer close(shutdownDone)
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := apiSrv.Shutdown(shutCtx); err != nil {
			fmt.Fprintf(stderr, "runtime shutdown: %v\n", err)
		}
		httpShutCtx, httpCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer httpCancel()
		if err := httpSrv.Shutdown(httpShutCtx); err != nil {
			slog.Warn("http server shutdown", "error", err)
		}
	})

	if *printReady {
		ready := map[string]any{
			"type":             "ready",
			"protocol_version": runtime.ProtocolVersion,
			"version":          Version,
			"url":              actualURL,
			"workspace":        rt.Config.Workspace,
			"pid":              os.Getpid(),
		}
		if generated {
			ready["token"] = authToken
		}
		b, _ := json.Marshal(ready)
		fmt.Fprintln(stdout, string(b))
	} else {
		logServeStartup(stdout, actualURL, authToken != "", generated)
	}

	err = httpSrv.Serve(ln)
	if !stopShutdown() {
		<-shutdownDone
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "serve error: %v\n", err)
		return 1
	}
	return 0
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func resolveServeAuthToken(bindHost, flagToken, envToken, cfgToken string) (token string, generated bool, err error) {
	token = cmp.Or(strings.TrimSpace(flagToken), strings.TrimSpace(envToken), strings.TrimSpace(cfgToken))
	if token == "" && !isLoopbackHost(bindHost) {
		buf := make([]byte, 24)
		if _, err := rand.Read(buf); err != nil {
			return "", false, fmt.Errorf("generate bearer token: %w", err)
		}
		token = hex.EncodeToString(buf)
		generated = true
	}
	if !isLoopbackHost(bindHost) && strings.TrimSpace(token) == "" {
		return "", false, fmt.Errorf("non-loopback bind %q requires a non-empty bearer token", bindHost)
	}
	return token, generated, nil
}

func logServeStartup(stdout io.Writer, urlStr string, authEnabled, generated bool) {
	if authEnabled {
		fmt.Fprintf(stdout, "Mote Agent Server listening on %s\n", urlStr)
		if generated {
			fmt.Fprintln(stdout, "Bearer authentication enabled (auto-generated ephemeral token; configure --token or MOTE_SERVE_TOKEN for a fixed credential).")
		} else {
			fmt.Fprintln(stdout, "Bearer authentication enabled.")
		}
		return
	}
	fmt.Fprintf(stdout, "Mote Agent Server + Web Terminal UI listening on %s\n", urlStr)
}

func runRPC(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rpc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rt, err := runtime.New(ctx, cf.toRuntimeOptions())
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	if err := rpc.NewServer(rt, stdin, stdout).Serve(ctx); err != nil {
		fmt.Fprintf(stderr, "rpc error: %v\n", err)
		return 1
	}
	return 0
}

func runACP(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rt, err := runtime.New(ctx, cf.toRuntimeOptions())
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	if err := acp.NewServer(rt, stdin, stdout).Serve(ctx); err != nil {
		fmt.Fprintf(stderr, "acp error: %v\n", err)
		return 1
	}
	return 0
}

func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rt, err := runtime.New(ctx, cf.toRuntimeOptions())
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	rep := rt.Doctor()
	if *asJSON {
		b, _ := json.Marshal(rep)
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	fmt.Fprintf(stdout, "Mote Doctor (v%s)\n", Version)
	fmt.Fprintf(stdout, "  Workspace:        %s (trusted=%v)\n", rep.Workspace, rep.TrustedWorkspace)
	fmt.Fprintf(stdout, "  Provider/Model:   %s / %s (key=%v)\n", rep.Provider, rep.Model, rep.APIKeyConfigured)
	fmt.Fprintf(stdout, "  Approval Mode:    %s\n", rep.ApprovalMode)
	fmt.Fprintf(stdout, "  OS Sandbox:       %s (available=%v, mode=%s)\n", rep.Sandbox.Backend, rep.Sandbox.Available, rep.Sandbox.Mode)
	if rep.Sandbox.Warning != "" {
		fmt.Fprintln(stdout, "  Warning:         ", rep.Sandbox.Warning)
	}
	fmt.Fprintf(stdout, "  agent-browser:    available=%v %s\n", rep.BrowserAvailable, rep.BrowserPath)
	fmt.Fprintf(stdout, "  Tools:            %d active, %d deferred\n", rep.ActiveTools, rep.DeferredTools)
	fmt.Fprintf(stdout, "  Skills:           %d\n", rep.SkillsCount)
	fmt.Fprintf(stdout, "  MoeJS Plugins:    %d\n", len(rep.Plugins))
	fmt.Fprintf(stdout, "  MCP Servers:      %d\n", len(rep.MCPServers))
	return 0
}

func runSessions(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rt, err := runtime.New(ctx, cf.toRuntimeOptions())
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	rest := fs.Args()
	sub := "list"
	if len(rest) > 0 {
		sub = rest[0]
	}
	switch sub {
	case "list":
		list, err := rt.Store.ListSessions(ctx, 50)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		for _, s := range list {
			fmt.Fprintf(stdout, "%s  %-10s  %-22s  %s\n", s.ID, s.Provider, s.Model, s.Title)
		}
	case "delete":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: mote sessions delete <session_id>")
			return 2
		}
		if err := rt.DeleteSession(ctx, rest[1]); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Deleted session %s\n", rest[1])
	case "fork":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: mote sessions fork <session_id>")
			return 2
		}
		f, err := rt.Fork(ctx, rest[1], "", "")
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Forked session: %s\n", f.ID)
	case "rewind":
		if len(rest) < 3 {
			fmt.Fprintln(stderr, "usage: mote sessions rewind <session_id> <message_id>")
			return 2
		}
		n, err := rt.Rewind(ctx, rest[1], rest[2])
		if err != nil {
			fmt.Fprintf(stderr, "rewind failed after restoring %d files: %v\n", n, err)
			return 1
		}
		fmt.Fprintf(stdout, "Rewound session %s (restored %d files)\n", rest[1], n)
	default:
		fmt.Fprintf(stderr, "unknown sessions subcommand %q\n", sub)
		return 2
	}
	return 0
}

func runAudit(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	sid := fs.String("session", "", "Filter by session ID")
	limit := fs.Int("limit", 50, "Max events")
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rt, err := runtime.New(ctx, cf.toRuntimeOptions())
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	events, err := rt.Store.ListAudit(ctx, *sid, *limit)
	if err != nil {
		fmt.Fprintf(stderr, "audit error: %v\n", err)
		return 1
	}
	if *asJSON {
		b, _ := json.Marshal(events)
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	for _, a := range events {
		fmt.Fprintf(stdout, "%s  %-10s  %-20s  %-12s  risk=%-5s  session=%s\n",
			a.Timestamp.Format(time.RFC3339), a.Category, a.Action, a.Outcome, a.RiskLevel, a.SessionID[:min(8, len(a.SessionID))])
	}
	return 0
}

// openMCPAuthURL launches the system browser for an OAuth authorization URL.
// Tests replace this hook to simulate a browser without external processes.
var openMCPAuthURL = func(rawURL string) error {
	var cmd *exec.Cmd
	switch goruntime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	if err := cmd.Start(); err != nil {
		// URL was printed; the user can open it manually.
		return nil
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			return
		}
	}()
	return nil
}

func parseCommonWithPositionals(fs *flag.FlagSet, args []string) ([]string, error) {
	valueFlags := map[string]bool{
		"workspace": true, "config": true, "provider": true, "model": true, "approval": true, "sandbox": true,
	}
	var flagArgs, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		trimmed := strings.TrimLeft(arg, "-")
		key, _, hasEq := strings.Cut(trimmed, "=")
		if !hasEq && valueFlags[key] {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("flag needs an argument: %s", arg)
			}
			flagArgs = append(flagArgs, arg, args[i+1])
			i++
			continue
		}
		flagArgs = append(flagArgs, arg)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	return positional, nil
}

func loadMCPConfig(cf *commonFlags) (config.Config, error) {
	ws := cf.workspace
	if strings.TrimSpace(ws) == "" {
		var err error
		ws, err = os.Getwd()
		if err != nil {
			return config.Config{}, err
		}
	}
	abs, err := filepath.Abs(ws)
	if err != nil {
		return config.Config{}, err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	cfg, _, err := config.Load(abs, cf.configPath, cf.trustProject || security.IsWorkspaceTrusted(abs))
	return cfg, err
}

func runMCP(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "login" || args[0] == "logout") {
		action := args[0]
		fs := flag.NewFlagSet("mcp "+action, flag.ContinueOnError)
		fs.SetOutput(stderr)
		cf := bindCommonFlags(fs)
		positional, err := parseCommonWithPositionals(fs, args[1:])
		if err != nil {
			return 2
		}
		if len(positional) != 1 {
			fmt.Fprintf(stderr, "usage: mote mcp %s [options] SERVER\n", action)
			return 2
		}
		name := positional[0]
		cfg, err := loadMCPConfig(cf)
		if err != nil {
			fmt.Fprintf(stderr, "config error: %v\n", err)
			return 1
		}
		server, ok := cfg.MCPServers[name]
		if !ok {
			fmt.Fprintf(stderr, "unknown MCP server %q\n", name)
			return 1
		}
		if server.OAuth == nil || !server.OAuth.Enabled {
			fmt.Fprintf(stderr, "MCP server %q does not enable oauth\n", name)
			return 1
		}
		store := mcp.NewOAuthStore(cfg.DataDir, cfg.Workspace)
		if action == "login" {
			if _, err := mcp.Login(ctx, store, name, server, mcp.LoginOptions{OpenURL: openMCPAuthURL, Progress: stdout}); err != nil {
				fmt.Fprintf(stderr, "mcp login failed: %v\n", err)
				return 1
			}
			fmt.Fprintf(stdout, "OAuth authorization stored for MCP server %q\n", name)
			return 0
		}
		if err := mcp.Logout(ctx, store, name, server); err != nil {
			fmt.Fprintf(stderr, "mcp logout failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Removed OAuth authorization for MCP server %q\n", name)
		return 0
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprintln(stdout, "Usage: mote mcp [status] [options] | mote mcp login [options] SERVER | mote mcp logout [options] SERVER")
		return 0
	}
	if len(args) > 0 && args[0] == "status" {
		args = args[1:]
	}
	return runInspect(ctx, "mcp", args, stdout, stderr)
}

func runInspect(ctx context.Context, what string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(what, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := bindCommonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rt, err := runtime.New(ctx, cf.toRuntimeOptions())
	if err != nil {
		fmt.Fprintf(stderr, "init error: %v\n", err)
		return 1
	}
	defer rt.Close()
	switch what {
	case "mcp":
		for _, s := range rt.MCP.Status() {
			extra := ""
			if s.ResourceCount > 0 {
				extra += fmt.Sprintf(" resources=%d", s.ResourceCount)
			}
			if s.PromptCount > 0 {
				extra += fmt.Sprintf(" prompts=%d", s.PromptCount)
			}
			if s.OAuth {
				extra += " oauth=true"
			}
			if s.AuthRequired {
				extra += " auth=required"
			}
			fmt.Fprintf(stdout, "%-18s  transport=%-6s  connected=%-5v  tools=%d%s  %s\n", s.Name, s.Transport, s.Connected, s.ToolCount, extra, s.Error)
		}
	case "skills":
		for _, s := range rt.ListSkills() {
			fmt.Fprintf(stdout, "%-20s  %s [%s] (%s)\n", s.Name, s.Description, s.Source, s.Path)
		}
	case "plugins":
		for _, p := range rt.Plugins.List() {
			fmt.Fprintf(stdout, "%-18s  tools=%v  hooks=%v  cmds=%v  %s\n", p.Name, p.Tools, p.Hooks, p.Commands, p.Error)
		}
	}
	return 0
}

func printHelp(w io.Writer) {
	fmt.Fprintf(w, `Mote v%s · Terminal coding agent

Usage:
  mote [options] ["prompt"]      Start an interactive session
  mote <command> [options]       Run a command

Examples:
  mote login                     Connect a model provider
  mote "检查当前项目"             Open the TUI and send the first prompt
  mote -- "doctor"               Send text that matches a subcommand name
  mote --model MODEL             Open the TUI with a model override
  mote -p "Summarize @README.md" Print one answer and exit
  mote run --json "Review this"  Return structured output
  mote serve --port 4096         Start the local web terminal and API

Workspace & sessions:
  tui [--session ID]             Open the terminal or resume by ID
  sessions                       list | fork | rewind | delete
  trust [path]                   Trust project configuration and extensions
  browser status|login|preview|stop|clear  Manage workbench Chrome
  doctor [--json]                Check providers, sandbox and tools
  audit                          Inspect the security log

Extensions & integrations:
  mcp | skills | plugins         Inspect configured extensions
  mcp login|logout SERVER        Authorize or revoke remote MCP OAuth
  serve                          HTTP, SSE, WebSocket and web terminal
  rpc                            JSON-RPC over stdio
  acp                            Agent Client Protocol for editors

Common options:
  --workspace DIR, --config FILE    Select workspace and configuration
  --provider NAME, --model MODEL    Override configured provider or model
  --session ID, --no-session        Resume by ID or use temporary storage
  --approval MODE                   auto | yolo (plan is read-only)
  --sandbox MODE                    read-only | workspace-write | off
  --no-net, --no-mcp                Disable sandbox networking or MCP
  --trust                           Trust project-local configuration

One-shot options:
  -p, --print, run, exec            Run once without opening the TUI
  --image FILE                      Attach an image (repeatable)
  --json, --output-format FORMAT    text | json | stream-json
  --output-file FILE                Save the final answer
  --output-schema SCHEMA            Validate against a JSON schema

Providers:
  DeepSeek (%s), OpenAI (%s), Anthropic (%s)
  Use mote login for custom OpenAI-compatible endpoints.

Help:
  mote run --help                   Full one-shot usage
  /help · /help coding · /help init Interactive commands and shortcuts
  -h, --help                        Show this help
  -v, --version                     Print version
`, Version, config.BuiltinProviders[0].EnvVar, config.BuiltinProviders[1].EnvVar, config.BuiltinProviders[2].EnvVar)
}
